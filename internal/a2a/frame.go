// Governing: ADR-0060 (agent relay), SPEC-0040 REQ-3 "The Callback Route"; SPEC-0019 (the
// StreamResponse shapes, received here in the client direction).
//
// The frame half of switchboard's A2A binding: the one JSON value a peer POSTs to the relay's
// callback route (internal/relay/callback.go). A frame is a Task, a TaskStatusUpdateEvent or a
// TaskArtifactUpdateEvent, in the A2A v0.3 shape the specs model (a `kind` discriminator, and
// `message/send` as the intake): design.md "Which A2A wire version the relay speaks". DecodeFrame
// reads exactly one value, refuses a member it does not know, and folds the three shapes into one
// Frame the store applies. Nothing here reads a todo or touches the network.

package a2a

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Frame kinds: the `kind` discriminators of the three StreamResponse shapes.
const (
	FrameKindTask           = "task"
	FrameKindStatusUpdate   = "status-update"
	FrameKindArtifactUpdate = "artifact-update"
)

// ErrInvalidFrame is a body that is not exactly one well-formed frame: not JSON, not an object,
// an unknown `kind`, a member outside the shape, trailing data, or a state outside the enum.
var ErrInvalidFrame = errors.New("a2a: invalid frame")

// Frame is one decoded callback frame, whichever of the three shapes it arrived as. State is ""
// when the frame carries no status (an artifact update without one); Artifacts is a JSON array
// (never nil) and Message the status message the peer attached, nil when none.
type Frame struct {
	Kind      string
	TaskID    string
	State     TaskState
	Final     bool
	Message   *Message
	Artifacts []Artifact
	Metadata  json.RawMessage
}

// wireFrame is the strict union of the three shapes' members. Decoding with
// DisallowUnknownFields refuses anything outside it, so a peer cannot park an unmodelled member.
type wireFrame struct {
	Kind      string          `json:"kind"`
	ID        string          `json:"id"`
	TaskID    string          `json:"taskId"`
	ContextID string          `json:"contextId"`
	Status    *wireStatus     `json:"status"`
	Final     *bool           `json:"final"`
	Artifact  *wireArtifact   `json:"artifact"`
	Append    *bool           `json:"append"`
	LastChunk *bool           `json:"lastChunk"`
	Artifacts []wireArtifact  `json:"artifacts"`
	History   []wireMessage   `json:"history"`
	Metadata  json.RawMessage `json:"metadata"`
}

type wireStatus struct {
	State     TaskState    `json:"state"`
	Message   *wireMessage `json:"message"`
	Timestamp string       `json:"timestamp"`
}

type wireArtifact struct {
	ArtifactID  string          `json:"artifactId"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parts       []wirePart      `json:"parts"`
	Extensions  json.RawMessage `json:"extensions"`
	Metadata    json.RawMessage `json:"metadata"`
}

type wireMessage struct {
	Role       string          `json:"role"`
	Parts      []wirePart      `json:"parts"`
	MessageID  string          `json:"messageId"`
	TaskID     string          `json:"taskId"`
	ContextID  string          `json:"contextId"`
	Extensions json.RawMessage `json:"extensions"`
	Metadata   json.RawMessage `json:"metadata"`
}

// wirePart is the part union: a text part, a data part, or a file part by URI or inline bytes.
// The members not of a part's kind are left empty by the peer and are refused only when the
// frame's part is not one of the three kinds.
type wirePart struct {
	Kind     string          `json:"kind"`
	Text     string          `json:"text"`
	Data     json.RawMessage `json:"data"`
	File     json.RawMessage `json:"file"`
	URI      string          `json:"uri"`
	Bytes    string          `json:"bytes"`
	MimeType string          `json:"mimeType"`
	Filename string          `json:"filename"`
}

// DecodeFrame reads one frame from body. It is strict on purpose (SPEC-0040 Security Checklist
// "Input validation"): the body must hold exactly one JSON object whose members are the shape's,
// whose `kind` is one of the three, whose state is a known TaskState, and whose parts are of a
// known kind. Anything else is ErrInvalidFrame naming the condition and never the peer's text.
func DecodeFrame(body []byte) (Frame, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var w wireFrame
	if err := dec.Decode(&w); err != nil {
		return Frame{}, fmt.Errorf("%w: not a frame object with known members", ErrInvalidFrame)
	}
	// dec.More alone is not enough: it reports false for a trailing character it cannot peek at
	// (a stray `}` or letter), so ask for the next token and require a clean end of input.
	if _, err := dec.Token(); err != io.EOF {
		return Frame{}, fmt.Errorf("%w: more than one value", ErrInvalidFrame)
	}
	f := Frame{Kind: w.Kind, Metadata: rawOrNull(w.Metadata)}
	switch w.Kind {
	case FrameKindTask:
		f.TaskID = w.ID
		if w.Status == nil {
			return Frame{}, fmt.Errorf("%w: task without a status", ErrInvalidFrame)
		}
		if w.ID == "" {
			return Frame{}, fmt.Errorf("%w: task without an id", ErrInvalidFrame)
		}
	case FrameKindStatusUpdate, FrameKindArtifactUpdate:
		f.TaskID = w.TaskID
		if w.TaskID == "" {
			return Frame{}, fmt.Errorf("%w: update without a task id", ErrInvalidFrame)
		}
		if w.Kind == FrameKindStatusUpdate && w.Status == nil {
			return Frame{}, fmt.Errorf("%w: status update without a status", ErrInvalidFrame)
		}
		if w.Kind == FrameKindArtifactUpdate {
			if w.Artifact == nil {
				return Frame{}, fmt.Errorf("%w: artifact update without an artifact", ErrInvalidFrame)
			}
			f.Artifacts = []Artifact{artifactOf(*w.Artifact)}
		}
	default:
		return Frame{}, fmt.Errorf("%w: unknown kind", ErrInvalidFrame)
	}
	if err := w.validParts(); err != nil {
		return Frame{}, err
	}
	if w.Final != nil {
		f.Final = *w.Final
	}
	if w.Status != nil {
		if !knownState(w.Status.State) {
			return Frame{}, fmt.Errorf("%w: unknown task state", ErrInvalidFrame)
		}
		f.State = w.Status.State
		f.Message = messageOf(w.Status.Message)
	}
	for _, a := range w.Artifacts {
		f.Artifacts = append(f.Artifacts, artifactOf(a))
	}
	if len(f.Artifacts) == 0 {
		f.Artifacts = []Artifact{}
	}
	if f.TaskID != "" && len(f.TaskID) > MaxTaskIDLen {
		return Frame{}, fmt.Errorf("%w: task id over the length limit", ErrInvalidFrame)
	}
	return f, nil
}

// validParts refuses a part whose kind is not text, data or file, wherever parts appear.
func (w wireFrame) validParts() error {
	check := func(parts []wirePart) error {
		for _, p := range parts {
			switch p.Kind {
			case "text", "data", "file":
			default:
				return fmt.Errorf("%w: part of unknown kind", ErrInvalidFrame)
			}
		}
		return nil
	}
	for _, a := range w.Artifacts {
		if err := check(a.Parts); err != nil {
			return err
		}
	}
	for _, m := range w.History {
		if err := check(m.Parts); err != nil {
			return err
		}
	}
	if w.Status != nil && w.Status.Message != nil {
		if err := check(w.Status.Message.Parts); err != nil {
			return err
		}
	}
	return nil
}

// rawOrNull returns raw when it holds a JSON value, else nil so the member is omitted.
func rawOrNull(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 || !json.Valid(raw) {
		return nil
	}
	return raw
}

// messageOf projects a wire status message, nil when there is none.
func messageOf(m *wireMessage) *Message {
	if m == nil {
		return nil
	}
	out := &Message{Role: Role(m.Role), MessageID: m.MessageID, TaskID: m.TaskID, ContextID: m.ContextID}
	for _, p := range m.Parts {
		out.Parts = append(out.Parts, Part{Kind: p.Kind, Text: p.Text, Data: rawOrNull(p.Data)})
	}
	return out
}

// knownState reports whether s is a TaskState a peer may send.
func knownState(s TaskState) bool {
	switch s {
	case TaskStateSubmitted, TaskStateWorking, TaskStateInputRequired, TaskStateAuthRequired,
		TaskStateCompleted, TaskStateFailed, TaskStateCanceled, TaskStateRejected:
		return true
	}
	return false
}

// artifactOf projects a wire artifact onto the package's Artifact, validating its parts.
func artifactOf(a wireArtifact) Artifact {
	out := Artifact{ArtifactID: a.ArtifactID, Name: a.Name, Parts: make([]Part, 0, len(a.Parts))}
	for _, p := range a.Parts {
		out.Parts = append(out.Parts, Part{Kind: p.Kind, Text: p.Text, Data: rawOrNull(p.Data)})
	}
	return out
}

// FrameArtifactsJSON encodes the frame's artifacts for a todo's result.
func (f Frame) ArtifactsJSON() []byte {
	b, err := json.Marshal(f.Artifacts)
	if err != nil {
		return []byte("[]")
	}
	return b
}
