package a2a

// What a peer's 2xx answer to a relay's send means (SPEC-0040 REQ-2). A2A carries its errors as
// JSON-RPC, so an HTTP 200 may hold an `error` and no work: the status alone is not a delivery.
// Everything here is a bounded fact about the answer (a task id, a code, a flag). The peer's own
// message text is never returned, so it cannot reach a log line or a row.
//
// Governing: ADR-0060, SPEC-0040 REQ-2 "The Relay POST", REQ-4.
//
// @joestump 12/29/2026 - Added for stump.wtf/switchboard#704.

import (
	"bytes"
	"encoding/json"
)

// JSON-RPC and A2A codes that say this message can never be accepted as sent.
const (
	codeParseError             = -32700
	codeInvalidRequest         = -32600
	codeMethodNotFound         = -32601
	codeInvalidParams          = -32602
	codePushNotSupported       = -32003
	codeContentTypeUnsupported = -32005
	codeVersionNotSupported    = -32009
)

// SendError is a JSON-RPC error a peer answered a send with.
type SendError struct {
	Code int
	// Busy: the peer says the input was not accepted and names when to try again
	// (`retryAfterMs` in an error detail's metadata). kagent answers so when no worker has room.
	// The code alone is not enough: -32004 also means "I do not support this at all".
	Busy bool
}

// Permanent reports a code that sending the same message again cannot change.
func (e SendError) Permanent() bool {
	switch e.Code {
	case codeParseError, codeInvalidRequest, codeMethodNotFound, codeInvalidParams,
		codePushNotSupported, codeContentTypeUnsupported, codeVersionNotSupported:
		return !e.Busy
	}
	return false
}

// SendAnswer is what a 2xx answer to a send says.
type SendAnswer struct {
	// TaskID is the first task the answer names, "" when it names none (a direct message reply).
	TaskID string
	// Err is the JSON-RPC error, set only when no task was named before it: an error that follows
	// a task ends the stream, not the work.
	Err *SendError
	// Ended is the task's last frame when that frame says `failed` or `rejected`, else nil.
	Ended *Frame
}

// ReadSendAnswer reads a 2xx body in either wire era, a plain envelope or an SSE stream of them.
// A body that is neither says nothing and reads as the zero SendAnswer, which is a delivery.
func ReadSendAnswer(body []byte) SendAnswer {
	var a SendAnswer
	for _, chunk := range jsonRPCChunks(body) {
		var env struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(chunk, &env); err != nil {
			continue
		}
		if e := rpcErrorOf(env.Error); e != nil {
			if a.TaskID == "" && a.Err == nil {
				a.Err = e
			}
			continue
		}
		if a.TaskID == "" {
			if a.TaskID = taskIDFromEnvelope(chunk); a.TaskID != "" {
				a.Err = nil
			}
		}
		if f, err := DecodeFrame(env.Result); err == nil && f.State != "" {
			a.Ended = nil
			if f.State == "failed" || f.State == "rejected" {
				a.Ended = &f
			}
		}
	}
	return a
}

// rpcErrorOf reads an envelope's `error` member; nil when it has none. An error that is not the
// JSON-RPC shape is still an error, with code 0.
func rpcErrorOf(raw json.RawMessage) *SendError {
	if raw = bytes.TrimSpace(raw); len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var e struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return &SendError{}
	}
	return &SendError{Code: e.Code, Busy: hasRetryAfter(e.Data)}
}

// hasRetryAfter reports whether any error detail's metadata names retryAfterMs. `data` is a list
// of details in A2A 1.0 and may be a single object before it.
func hasRetryAfter(data json.RawMessage) bool {
	type detail struct {
		Metadata map[string]json.RawMessage `json:"metadata"`
	}
	var many []json.RawMessage
	if err := json.Unmarshal(data, &many); err != nil {
		many = []json.RawMessage{data}
	}
	for _, raw := range many {
		var d detail
		if err := json.Unmarshal(raw, &d); err != nil {
			continue
		}
		if _, ok := d.Metadata["retryAfterMs"]; ok {
			return true
		}
	}
	return false
}
