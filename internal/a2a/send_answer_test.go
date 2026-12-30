package a2a

import "testing"

// kagentBusy is the answer kagent 1.0.2 gives when no worker has room: HTTP 200 with this body
// (a2a-go v2.7.0 ToJSONRPCError over its ErrSendNotAccepted).
const kagentBusy = `{"jsonrpc":"2.0","id":"m1","error":{"code":-32004,"message":"input was not accepted; retry after the session becomes available","data":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_OPERATION","domain":"a2a-protocol.org","metadata":{"reason":"KAGENT_SEND_NOT_ACCEPTED","retryAfterMs":"100","timestamp":"2026-12-29T00:00:00Z"}}]}}`

func TestReadSendAnswer(t *testing.T) {
	const task10 = `{"jsonrpc":"2.0","id":"m1","result":{"task":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_WORKING"}}}}`
	const failed10 = `{"jsonrpc":"2.0","id":"m1","result":{"statusUpdate":{"taskId":"t1","contextId":"c1","status":{"state":"TASK_STATE_FAILED"}}}}`
	const internal = `{"jsonrpc":"2.0","id":"m1","error":{"code":-32603,"message":"boom"}}`
	for _, tc := range []struct {
		name, body            string
		taskID                string
		err, busy, perm, ends bool
		code                  int
	}{
		{name: "empty body", body: ""},
		{name: "not json", body: "hello"},
		{name: "null error is no error", body: `{"jsonrpc":"2.0","error":null,"result":{"kind":"message","messageId":"x","role":"agent","parts":[]}}`},
		{name: "message reply, no task", body: `{"jsonrpc":"2.0","result":{"message":{"messageId":"x","role":"ROLE_AGENT","parts":[{"text":"hi"}]}}}`},
		{name: "v0.3 task", body: `{"jsonrpc":"2.0","result":{"kind":"task","id":"t0","status":{"state":"working"}}}`, taskID: "t0"},
		{name: "v0.3 rejected task", body: `{"jsonrpc":"2.0","result":{"kind":"task","id":"t0","status":{"state":"rejected"}}}`, taskID: "t0", ends: true},
		{name: "kagent busy", body: kagentBusy, err: true, busy: true, code: -32004},
		{name: "kagent busy over sse", body: ": keep-alive\n\ndata: " + kagentBusy + "\n\n", err: true, busy: true, code: -32004},
		{name: "unsupported, no hint", body: `{"error":{"code":-32004,"message":"no"}}`, err: true, code: -32004},
		{name: "single detail object", body: `{"error":{"code":-32000,"data":{"metadata":{"retryAfterMs":"5"}}}}`, err: true, busy: true, code: -32000},
		{name: "invalid params", body: `{"error":{"code":-32602,"message":"bad"}}`, err: true, perm: true, code: -32602},
		{name: "internal", body: internal, err: true, code: -32603},
		{name: "error of an unknown shape", body: `{"error":"nope"}`, err: true},
		{name: "task then failed", body: "data: " + task10 + "\n\ndata: " + failed10 + "\n\n", taskID: "t1", ends: true},
		{name: "error after a task ends the stream only", body: "data: " + task10 + "\n\ndata: " + internal + "\n\n", taskID: "t1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := ReadSendAnswer([]byte(tc.body))
			if a.TaskID != tc.taskID || (a.Err != nil) != tc.err || (a.Ended != nil) != tc.ends {
				t.Fatalf("answer = %+v (err %+v), want task %q err %v ended %v", a, a.Err, tc.taskID, tc.err, tc.ends)
			}
			if a.Err != nil && (a.Err.Code != tc.code || a.Err.Busy != tc.busy || a.Err.Permanent() != tc.perm) {
				t.Fatalf("rpc error = %+v permanent %v, want code %d busy %v permanent %v", *a.Err, a.Err.Permanent(), tc.code, tc.busy, tc.perm)
			}
		})
	}
}
