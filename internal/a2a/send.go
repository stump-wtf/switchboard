// Governing: ADR-0060 (agent relay: server push of todos into A2A sessions), SPEC-0040 REQ-2 "The
// Relay POST"; SPEC-0019 (the PushNotificationConfig shape, registered here in the client
// direction).
//
// The client half of switchboard's A2A binding: the `message/send` request the agent relay POSTs to
// a peer's card `url`, and the Task id it reads back. The server half (a2a.go) terminates JSON-RPC
// on switchboard's own surface; this file only models the wire shapes a relay puts on a peer's.
//
// @joestump 12/21/2026 - Added the A2A 1.0 sender dialect (#679): IsV10 keys the wire off the
//   card's protocolVersion, beside the SendStreamingMessage method and A2A-Version header
//   constants, the tenant fields, and the server-sent-event-aware Task id read.

package a2a

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

// MethodSendMessage is A2A v0.3's request/response intake: one message in, a Task or a Message out.
const MethodSendMessage = "message/send"

// The A2A 1.0 wire names (#679): kagent 1.0.2 serves the JSON-RPC methods under their gRPC
// transcoding names and stamps every request with the version header. The relay picks the dialect
// off the peer card's protocolVersion — IsV10 — and speaks 1.0 to a peer whose card names it.
const (
	// MethodSendStreamingMessage is A2A 1.0's intake: one message in, and back a stream of Task,
	// Message, TaskStatusUpdateEvent and TaskArtifactUpdateEvent frames as server-sent events.
	MethodSendStreamingMessage = "SendStreamingMessage"
	// MethodListTasksV10 is A2A 1.0's task listing. The relay does not call it; the dialect names it
	// because a 1.0 peer's own docs do, and the name is the one a future read path reaches for.
	// (The task surface's own listing key is tasks_handler.go's MethodListTasks = "tasks/list".)
	MethodListTasksV10 = "ListTasks"
	// HeaderA2AVersion carries the protocol version on every A2A 1.0 request.
	HeaderA2AVersion = "A2A-Version"
	// ProtocolVersionV10 is the version a 1.0 peer is spoken to with.
	ProtocolVersionV10 = "1.0"
)

// IsV10 reports whether a peer card's protocolVersion names the A2A 1.0 wire: any "1.x". An empty
// version is the v0.3 default — the dialect switchboard has always spoken.
func IsV10(protocolVersion string) bool {
	return strings.HasPrefix(strings.TrimSpace(protocolVersion), "1.")
}

// MaxSummaryRunes bounds the relayed message's text part: the doorbell's summary, truncated to 200
// characters (SPEC-0040 REQ-2).
const MaxSummaryRunes = 200

// MaxTaskIDLen bounds the Task id a relay records, so a peer cannot park an unbounded string on a
// todo.
const MaxTaskIDLen = 256

// PushNotificationConfig is SPEC-0019's shape. Registered by the relay so the peer's task-state
// frames come back to switchboard's own callback route: URL is that route, carrying the per-relay
// token; Token is the same token for a peer that verifies it out of band; ID is the config's id.
// A relay's config sets no authentication: the token in the path is the credential (ADR-0012).
// Tenant is the 1.0-era routing tenant of the interface the send goes to, empty when the card
// names none.
type PushNotificationConfig struct {
	ID             string          `json:"id,omitempty"`
	TaskID         string          `json:"taskId,omitempty"`
	Tenant         string          `json:"tenant,omitempty"`
	URL            string          `json:"url"`
	Token          string          `json:"token,omitempty"`
	Authentication json.RawMessage `json:"authentication,omitempty"`
}

// SendConfiguration is the `configuration` member of a send's params: where the push config
// rides. The two push-config members are the same shape under the two eras' names: v0.3 spells it
// `pushNotificationConfig`, 1.0 moved it under the task as `taskPushNotificationConfig`. A send
// sets the one its dialect names.
type SendConfiguration struct {
	AcceptedOutputModes        []string                `json:"acceptedOutputModes,omitempty"`
	PushNotificationConfig     *PushNotificationConfig `json:"pushNotificationConfig,omitempty"`
	TaskPushNotificationConfig *PushNotificationConfig `json:"taskPushNotificationConfig,omitempty"`
	HistoryLength              *int                    `json:"historyLength,omitempty"`
	ReturnImmediately          *bool                   `json:"returnImmediately,omitempty"`
}

// SendParams is the `params` of a send request: the message, its configuration, and optional
// metadata. Tenant is the 1.0-era routing tenant of the interface the send goes to (the card's
// `supportedInterfaces[].tenant`), empty when the peer names none; v0.3 params omit it.
type SendParams struct {
	Tenant        string             `json:"tenant,omitempty"`
	Message       Message            `json:"message"`
	Configuration *SendConfiguration `json:"configuration,omitempty"`
	Metadata      json.RawMessage    `json:"metadata,omitempty"`
}

// SendRequest is a JSON-RPC 2.0 send request, in either dialect's method name.
type SendRequest struct {
	JSONRPC string     `json:"jsonrpc"`
	ID      string     `json:"id"`
	Method  string     `json:"method"`
	Params  SendParams `json:"params"`
}

// channelClose matches a literal </channel> close tag in any case, so payload-derived text can
// never break out of a harness's <channel> wrapper (SPEC-0011 REQ "Sender Gate and Injection
// Safety").
var channelClose = regexp.MustCompile(`(?i)</channel>`)

// NeutralizeSummary is the SPEC-0011 neutralization applied to every push's sender-written text:
// </channel> is defused and newlines collapse, so the summary stays one legible line. It keeps the
// rune count, so truncating first yields the same length of summary.
func NeutralizeSummary(s string) string {
	s = channelClose.ReplaceAllString(s, "«/channel»")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// TruncateRunes cuts s to at most n runes.
func TruncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// SummaryText is the relay's text part: the todo's title, neutralized and cut at MaxSummaryRunes.
// An empty title yields a placeholder so the part is never blank.
func SummaryText(title string) string {
	s := TruncateRunes(NeutralizeSummary(title), MaxSummaryRunes)
	if s == "" {
		return "(no summary)"
	}
	return s
}

// TaskIDFromSendResponse reads the id of the Task a peer answered with. The response is advisory
// (design.md "A slow responder is a timeout"): anything that is not a Task (a Message, an error
// envelope, a body that is not JSON) carries no id, so this returns "" and never fails.
//
// It reads both wire shapes the relay dials (#679). A v0.3 `message/send` answers one JSON-RPC
// envelope whose result is a Task — with the `kind: "task"` discriminator or bare — or a Message.
// An A2A 1.0 `SendStreamingMessage` answers a stream of JSON-RPC envelopes, one per `data:` line
// of a server-sent-event body, whose result is the StreamResponse union: `task`, `message`,
// `statusUpdate` or `artifactUpdate`, task states spelled TASK_STATE_*. The first envelope
// carrying a task id wins; a body that is neither shape carries none.
func TaskIDFromSendResponse(body []byte) string {
	for _, chunk := range jsonRPCChunks(body) {
		if id := taskIDFromEnvelope(chunk); id != "" {
			return id
		}
	}
	return ""
}

// jsonRPCChunks splits a response body into the JSON-RPC envelopes it carries: the whole body for
// a plain JSON answer (v0.3, or 1.0's non-streaming shape), one chunk per `data:` line for a
// server-sent-event stream. SSE comment lines (`: keep-alive`) and the `id:`/`event:` lines carry
// nothing to read and are skipped.
func jsonRPCChunks(body []byte) [][]byte {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return [][]byte{trimmed}
	}
	var out [][]byte
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		if data := bytes.TrimSpace(line[len("data:"):]); len(data) > 0 {
			out = append(out, data)
		}
	}
	return out
}

// taskIDFromEnvelope reads one JSON-RPC response envelope's task id, in either era's result
// shape. An error envelope, a result that is not an object, or a result carrying no task id reads
// as "".
func taskIDFromEnvelope(chunk []byte) string {
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(chunk, &env); err != nil || len(env.Result) == 0 || len(env.Error) > 0 {
		return ""
	}
	var result struct {
		Kind   string           `json:"kind"`
		ID     string           `json:"id"`
		Status *TaskStatus      `json:"status"`
		Task   *json.RawMessage `json:"task"`
		// The A2A 1.0 StreamResponse union: exactly one member, named after the event.
		StatusUpdate   json.RawMessage `json:"statusUpdate"`
		ArtifactUpdate json.RawMessage `json:"artifactUpdate"`
		Message        json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		return ""
	}
	id := ""
	switch {
	case result.Kind == "task" && result.ID != "":
		id = result.ID
	case result.Kind == "" && result.ID != "" && result.Status != nil:
		id = result.ID
	case result.Kind == "" && result.Task != nil:
		var task struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(*result.Task, &task); err != nil || task.ID == "" {
			return ""
		}
		id = task.ID
	case len(result.StatusUpdate) > 0:
		var ev struct {
			TaskID string `json:"taskId"`
		}
		if err := json.Unmarshal(result.StatusUpdate, &ev); err != nil {
			return ""
		}
		id = ev.TaskID
	case len(result.ArtifactUpdate) > 0:
		var ev struct {
			TaskID string `json:"taskId"`
		}
		if err := json.Unmarshal(result.ArtifactUpdate, &ev); err != nil {
			return ""
		}
		id = ev.TaskID
	case len(result.Message) > 0:
		var ev struct {
			TaskID string `json:"taskId"`
		}
		if err := json.Unmarshal(result.Message, &ev); err != nil {
			return ""
		}
		id = ev.TaskID
	default:
		return ""
	}
	if len(id) > MaxTaskIDLen {
		return ""
	}
	return id
}
