// Governing: ADR-0060 (agent relay), SPEC-0040 REQ-3 "The Callback Route"; SPEC-0019 (the
// StreamResponse shapes, received here in the client direction).
//
// The frame half of switchboard's A2A binding: the one JSON value a peer POSTs to the relay's
// callback route (internal/relay/callback.go). A frame is a Task, a TaskStatusUpdateEvent or a
// TaskArtifactUpdateEvent, and DecodeFrame reads exactly one value, refuses a member it does not
// know, and folds the shapes into one Frame the store applies. Nothing here reads a todo or
// touches the network.
//
// Both wire eras decode (#679). A v0.3 peer POSTs the shape the specs model: a `kind`
// discriminator ("task", "status-update", "artifact-update") beside the members. A 1.0 peer (kagent
// 1.0.2 and friends) POSTs the StreamResponse union: exactly one member named after the event —
// `task`, `statusUpdate`, `artifactUpdate` or `message` — with task states spelled TASK_STATE_*.
// The union's members nest the same objects the v0.3 frame spreads top-level, so both fold into
// the one Frame. design.md "Which A2A wire version the relay speaks".
//
// @joestump 12/21/2026 - Decodes the A2A 1.0 StreamResponse union (#679) beside the v0.3 shapes:
//   the task/statusUpdate/artifactUpdate/message members, TASK_STATE_* states, and kind-less parts.

package a2a

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Frame kinds: the `kind` discriminators of the three StreamResponse shapes.
const (
	FrameKindTask           = "task"
	FrameKindStatusUpdate   = "status-update"
	FrameKindArtifactUpdate = "artifact-update"
	// FrameKindMessage is the A2A 1.0 union's bare Message event: the agent's words without a
	// task status attached. v0.3 carries messages the same way inside its response envelopes;
	// the 1.0 union names the member `message`, and the frame keeps that name so the audit row
	// can tell the shapes apart (#679).
	FrameKindMessage = "message"
)

// ErrInvalidFrame is a body that is not exactly one well-formed frame: not JSON, not an object,
// an unknown `kind`, a member outside the shape, trailing data, or a state outside the enum.
var ErrInvalidFrame = errors.New("a2a: invalid frame")

// Frame is one decoded callback frame, whichever of the shapes it arrived as. State is ""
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

// wireFrame is the strict union of the shapes' members: the v0.3 `kind` discriminator and its
// members, beside the A2A 1.0 StreamResponse union's four event members. Decoding with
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
	// The A2A 1.0 union: exactly one of these four carries the frame when a 1.0 peer POSTs its
	// push notifications (#679). A v0.3 frame carries `kind` and the members above instead.
	Task10           *wireTask10           `json:"task"`
	StatusUpdate10   *wireStatusUpdate10   `json:"statusUpdate"`
	ArtifactUpdate10 *wireArtifactUpdate10 `json:"artifactUpdate"`
	Message10        *wireMessage          `json:"message"`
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
// frame's part is not one of the three kinds. The v0.3 spellings (uri, mimeType, bytes) and the
// 1.0 ones (url, mediaType, raw) are both known members; a part carries the set its era uses.
type wirePart struct {
	Kind      string          `json:"kind"`
	Text      string          `json:"text"`
	Data      json.RawMessage `json:"data"`
	File      json.RawMessage `json:"file"`
	URI       string          `json:"uri"`
	URL       string          `json:"url"`
	Bytes     string          `json:"bytes"`
	Raw       json.RawMessage `json:"raw"`
	MimeType  string          `json:"mimeType"`
	MediaType string          `json:"mediaType"`
	Filename  string          `json:"filename"`
	Metadata  json.RawMessage `json:"metadata"`
}

// wireTask10 is the A2A 1.0 `task` member of the StreamResponse union: the Task object the v0.3
// frame spreads across its top-level `id`, `status`, `artifacts` and `history` members, nested
// under one member instead.
type wireTask10 struct {
	ID        string          `json:"id"`
	ContextID string          `json:"contextId"`
	Status    *wireStatus     `json:"status"`
	Artifacts []wireArtifact  `json:"artifacts"`
	History   []wireMessage   `json:"history"`
	Metadata  json.RawMessage `json:"metadata"`
}

// wireStatusUpdate10 is the A2A 1.0 `statusUpdate` member: the status event, whose proto carries
// no `final` of its own — the terminal states end the todo all the same.
type wireStatusUpdate10 struct {
	ContextID string          `json:"contextId"`
	Status    *wireStatus     `json:"status"`
	TaskID    string          `json:"taskId"`
	Metadata  json.RawMessage `json:"metadata"`
}

// wireArtifactUpdate10 is the A2A 1.0 `artifactUpdate` member.
type wireArtifactUpdate10 struct {
	Artifact  *wireArtifact   `json:"artifact"`
	ContextID string          `json:"contextId"`
	TaskID    string          `json:"taskId"`
	Append    *bool           `json:"append"`
	LastChunk *bool           `json:"lastChunk"`
	Metadata  json.RawMessage `json:"metadata"`
}

// DecodeFrame reads one frame from body. It is strict on purpose (SPEC-0040 Security Checklist
// "Input validation"): the body must hold exactly one JSON object whose members are the shape's,
// whose `kind` (v0.3) or union member (1.0) picks the shape, whose state is a known TaskState in
// either era's spelling, and whose parts are of a known kind. Anything else is ErrInvalidFrame
// naming the condition and never the peer's text.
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
	f := Frame{Metadata: rawOrNull(w.Metadata)}
	switch {
	case w.Kind != "":
		// v0.3: `kind` discriminates the three shapes.
		f.Kind = w.Kind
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
	case w.Task10 != nil:
		f.Kind = FrameKindTask
		f.TaskID = w.Task10.ID
		if w.Task10.ID == "" {
			return Frame{}, fmt.Errorf("%w: task without an id", ErrInvalidFrame)
		}
		if w.Task10.Status == nil {
			return Frame{}, fmt.Errorf("%w: task without a status", ErrInvalidFrame)
		}
		if !knownState(w.Task10.Status.State) {
			return Frame{}, fmt.Errorf("%w: unknown task state", ErrInvalidFrame)
		}
		f.State = normalizeState(w.Task10.Status.State)
		f.Message = messageOf(w.Task10.Status.Message)
		for _, a := range w.Task10.Artifacts {
			f.Artifacts = append(f.Artifacts, artifactOf(a))
		}
	case w.StatusUpdate10 != nil:
		f.Kind = FrameKindStatusUpdate
		f.TaskID = w.StatusUpdate10.TaskID
		if f.TaskID == "" {
			return Frame{}, fmt.Errorf("%w: update without a task id", ErrInvalidFrame)
		}
		if w.StatusUpdate10.Status == nil {
			return Frame{}, fmt.Errorf("%w: status update without a status", ErrInvalidFrame)
		}
		if !knownState(w.StatusUpdate10.Status.State) {
			return Frame{}, fmt.Errorf("%w: unknown task state", ErrInvalidFrame)
		}
		f.State = normalizeState(w.StatusUpdate10.Status.State)
		f.Message = messageOf(w.StatusUpdate10.Status.Message)
	case w.ArtifactUpdate10 != nil:
		f.Kind = FrameKindArtifactUpdate
		f.TaskID = w.ArtifactUpdate10.TaskID
		if f.TaskID == "" {
			return Frame{}, fmt.Errorf("%w: update without a task id", ErrInvalidFrame)
		}
		if w.ArtifactUpdate10.Artifact == nil {
			return Frame{}, fmt.Errorf("%w: artifact update without an artifact", ErrInvalidFrame)
		}
		f.Artifacts = []Artifact{artifactOf(*w.ArtifactUpdate10.Artifact)}
	case w.Message10 != nil:
		f.Kind = FrameKindMessage
		f.TaskID = w.Message10.TaskID
		f.Message = messageOf(w.Message10)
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
		f.State = normalizeState(w.Status.State)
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

// normalizeState folds an A2A 1.0 task state — the proto enum's wire spelling,
// TASK_STATE_WORKING and friends (#679) — onto the v0.3-style TaskState the store's transitions
// switch on. A v0.3 spelling passes through untouched; TASK_STATE_UNSPECIFIED projects the
// explicit unknown rather than an empty string.
func normalizeState(s TaskState) TaskState {
	const prefix = "TASK_STATE_"
	if !strings.HasPrefix(string(s), prefix) {
		return s
	}
	suffix := strings.ToLower(strings.ReplaceAll(string(s)[len(prefix):], "_", "-"))
	switch suffix {
	case "submitted":
		return TaskStateSubmitted
	case "working":
		return TaskStateWorking
	case "completed":
		return TaskStateCompleted
	case "failed":
		return TaskStateFailed
	case "canceled":
		return TaskStateCanceled
	case "input-required":
		return TaskStateInputRequired
	case "auth-required":
		return TaskStateAuthRequired
	case "rejected":
		return TaskStateRejected
	default:
		return TaskStateUnknown
	}
}

// validParts refuses a part whose kind is not text, data or file, wherever parts appear. A 1.0
// part carries no discriminator: its content is the member it has (text, raw, data or url), and
// partOf projects the kind from it, so an empty kind is valid there.
func (w wireFrame) validParts() error {
	check := func(parts []wirePart) error {
		for _, p := range parts {
			switch p.Kind {
			case "text", "data", "file":
			case "":
				// The 1.0 spelling: the content member decides, in partOf.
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
	// The 1.0 union nests the same members under its four event names.
	if w.Task10 != nil {
		for _, a := range w.Task10.Artifacts {
			if err := check(a.Parts); err != nil {
				return err
			}
		}
		for _, m := range w.Task10.History {
			if err := check(m.Parts); err != nil {
				return err
			}
		}
		if w.Task10.Status != nil && w.Task10.Status.Message != nil {
			if err := check(w.Task10.Status.Message.Parts); err != nil {
				return err
			}
		}
	}
	if w.StatusUpdate10 != nil && w.StatusUpdate10.Status != nil && w.StatusUpdate10.Status.Message != nil {
		if err := check(w.StatusUpdate10.Status.Message.Parts); err != nil {
			return err
		}
	}
	if w.ArtifactUpdate10 != nil && w.ArtifactUpdate10.Artifact != nil {
		if err := check(w.ArtifactUpdate10.Artifact.Parts); err != nil {
			return err
		}
	}
	if w.Message10 != nil {
		if err := check(w.Message10.Parts); err != nil {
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
		out.Parts = append(out.Parts, partOf(p))
	}
	return out
}

// partOf projects one wire part onto the package's Part, folding a 1.0 part's content member
// into the v0.3-style Kind the store's text join reads: data when the part carries a JSON value,
// text when it carries text, file otherwise (raw bytes, a URI, or an inline file). A v0.3 part's
// own kind passes through.
func partOf(p wirePart) Part {
	kind := p.Kind
	if kind == "" {
		switch {
		case len(p.Data) > 0:
			kind = "data"
		case p.Text != "":
			kind = "text"
		default:
			kind = "file"
		}
	}
	return Part{Kind: kind, Text: p.Text, Data: rawOrNull(p.Data)}
}

// knownState reports whether s is a TaskState a peer may send, in either era's spelling.
func knownState(s TaskState) bool {
	switch normalizeState(s) {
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
		out.Parts = append(out.Parts, partOf(p))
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
