// Governing: ADR-0060 (agent relay: server push of todos into A2A sessions), SPEC-0040 REQ-2 "The
// Relay POST"; SPEC-0019 (the PushNotificationConfig shape, registered here in the client
// direction).
//
// The client half of switchboard's A2A binding: the `message/send` request the agent relay POSTs to
// a peer's card `url`, and the Task id it reads back. The server half (a2a.go) terminates JSON-RPC
// on switchboard's own surface; this file only models the wire shapes a relay puts on a peer's.

package a2a

import (
	"encoding/json"
	"regexp"
	"strings"
)

// MethodSendMessage is A2A's request/response intake: one message in, a Task or a Message out.
const MethodSendMessage = "message/send"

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
type PushNotificationConfig struct {
	ID             string          `json:"id,omitempty"`
	TaskID         string          `json:"taskId,omitempty"`
	URL            string          `json:"url"`
	Token          string          `json:"token,omitempty"`
	Authentication json.RawMessage `json:"authentication,omitempty"`
}

// SendConfiguration is the `configuration` member of `message/send` params: where the push
// config rides.
type SendConfiguration struct {
	AcceptedOutputModes    []string                `json:"acceptedOutputModes,omitempty"`
	PushNotificationConfig *PushNotificationConfig `json:"pushNotificationConfig,omitempty"`
	HistoryLength          *int                    `json:"historyLength,omitempty"`
	ReturnImmediately      *bool                   `json:"returnImmediately,omitempty"`
}

// SendParams is the `params` of a `message/send` request: the message, its configuration, and
// optional metadata.
type SendParams struct {
	Message       Message            `json:"message"`
	Configuration *SendConfiguration `json:"configuration,omitempty"`
	Metadata      json.RawMessage    `json:"metadata,omitempty"`
}

// SendRequest is a JSON-RPC 2.0 `message/send` request.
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

// TaskIDFromSendResponse reads the id of the Task a peer answered a `message/send` with. The
// response is advisory (design.md "A slow responder is a timeout"): anything that is not a Task
// (a Message, an error envelope, a body that is not JSON) carries no id, so this returns "" and
// never fails. It accepts both the `kind: "task"` discriminator and a bare Task object.
func TaskIDFromSendResponse(body []byte) string {
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil || len(env.Result) == 0 || len(env.Error) > 0 {
		return ""
	}
	var result struct {
		Kind   string           `json:"kind"`
		ID     string           `json:"id"`
		Status *TaskStatus      `json:"status"`
		Task   *json.RawMessage `json:"task"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		return ""
	}
	switch {
	case result.Kind == "task" && result.ID != "":
	case result.Kind == "" && result.ID != "" && result.Status != nil:
	case result.Kind == "" && result.Task != nil:
		var task struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(*result.Task, &task); err != nil || task.ID == "" {
			return ""
		}
		result.ID = task.ID
	default:
		return ""
	}
	if len(result.ID) > MaxTaskIDLen {
		return ""
	}
	return result.ID
}
