package a2a

// The callback frame decoder (SPEC-0040 REQ-3): the three StreamResponse shapes fold into one
// Frame, and a body outside them is refused without echoing the peer's text.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDecodeFrameAcceptsTheThreeShapes(t *testing.T) {
	cases := []struct {
		name, body string
		kind       string
		state      TaskState
		final      bool
		artifacts  int
	}{
		{"task", `{"kind":"task","id":"task-7","contextId":"inbox","status":{"state":"completed","timestamp":"t"},
			"artifacts":[{"artifactId":"a1","name":"diff","parts":[{"kind":"text","text":"done"},{"kind":"data","data":{"x":1}}]}]}`,
			FrameKindTask, TaskStateCompleted, false, 1},
		{"bare status update", `{"kind":"status-update","taskId":"task-7","contextId":"inbox","status":{"state":"working"},"final":false}`,
			FrameKindStatusUpdate, TaskStateWorking, false, 0},
		{"status update with a message", `{"kind":"status-update","taskId":"task-7","status":{"state":"failed","message":{"role":"agent","parts":[{"kind":"text","text":"nope"}]}},"final":true}`,
			FrameKindStatusUpdate, TaskStateFailed, true, 0},
		{"artifact update", `{"kind":"artifact-update","taskId":"task-7","contextId":"inbox","artifact":{"artifactId":"a2","parts":[{"kind":"file","uri":"https://x.example/f","mimeType":"text/plain"}]},"append":false,"lastChunk":true}`,
			FrameKindArtifactUpdate, "", false, 1},
		{"file part inline bytes", `{"kind":"artifact-update","taskId":"task-7","artifact":{"artifactId":"a3","parts":[{"kind":"file","bytes":"AAAA","filename":"f.txt"}]}}`,
			FrameKindArtifactUpdate, "", false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := DecodeFrame([]byte(tc.body))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if f.Kind != tc.kind || f.State != tc.state || f.Final != tc.final || f.TaskID != "task-7" {
				t.Fatalf("frame = %+v", f)
			}
			if len(f.Artifacts) != tc.artifacts {
				t.Fatalf("artifacts = %d, want %d", len(f.Artifacts), tc.artifacts)
			}
			if f.Artifacts == nil {
				t.Fatal("artifacts are nil, want an empty array")
			}
			if _, err := json.Marshal(f.Artifacts); err != nil {
				t.Fatalf("artifacts do not encode: %v", err)
			}
		})
	}
}

// TestDecodeFrameAcceptsTheV10Union covers the A2A 1.0 StreamResponse union (#679): a 1.0 peer
// POSTs the frame as exactly one member named after the event — task, statusUpdate, artifactUpdate
// or message — with task states spelled TASK_STATE_* and parts that carry their content member
// directly and no `kind` discriminator. Both eras fold into the one Frame, and a 1.0 part's kind
// is projected from the member it carries (data, text or file).
func TestDecodeFrameAcceptsTheV10Union(t *testing.T) {
	cases := []struct {
		name, body string
		kind       string
		state      TaskState
		final      bool
		artifacts  int
		// partKinds is the projected Kind of each part of the first artifact, in order; nil when
		// the frame carries no artifact.
		partKinds []string
	}{
		{"task member", `{"task":{"id":"task-7","contextId":"inbox","status":{"state":"TASK_STATE_COMPLETED","timestamp":"t"},
			"artifacts":[{"artifactId":"a1","name":"diff","parts":[{"text":"done"},{"data":{"x":1}}]}]}}`,
			FrameKindTask, TaskStateCompleted, false, 1, []string{"text", "data"}},
		{"status update", `{"statusUpdate":{"taskId":"task-7","contextId":"inbox","status":{"state":"TASK_STATE_WORKING"}}}`,
			FrameKindStatusUpdate, TaskStateWorking, false, 0, nil},
		{"status update with a message", `{"statusUpdate":{"taskId":"task-7","status":{"state":"TASK_STATE_FAILED","message":{"role":"agent","parts":[{"text":"nope"}]}}},"final":true}`,
			FrameKindStatusUpdate, TaskStateFailed, true, 0, nil},
		{"artifact update", `{"artifactUpdate":{"taskId":"task-7","contextId":"inbox","artifact":{"artifactId":"a2","parts":[{"uri":"https://x.example/f","mimeType":"text/plain"}]},"append":false,"lastChunk":true}}`,
			FrameKindArtifactUpdate, "", false, 1, []string{"file"}},
		{"file part inline raw", `{"artifactUpdate":{"taskId":"task-7","artifact":{"artifactId":"a3","parts":[{"raw":"AAAA","mediaType":"text/plain","filename":"f.txt"}]}}}`,
			FrameKindArtifactUpdate, "", false, 1, []string{"file"}},
		{"message member", `{"message":{"taskId":"task-7","role":"agent","parts":[{"text":"hello"}],"messageId":"m1"}}`,
			FrameKindMessage, "", false, 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := DecodeFrame([]byte(tc.body))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if f.Kind != tc.kind || f.State != tc.state || f.Final != tc.final || f.TaskID != "task-7" {
				t.Fatalf("frame = %+v", f)
			}
			if len(f.Artifacts) != tc.artifacts {
				t.Fatalf("artifacts = %d, want %d", len(f.Artifacts), tc.artifacts)
			}
			if f.Artifacts == nil {
				t.Fatal("artifacts are nil, want an empty array")
			}
			for i, want := range tc.partKinds {
				if got := f.Artifacts[0].Parts[i].Kind; got != want {
					t.Errorf("artifact part %d kind = %q, want %q", i, got, want)
				}
			}
			if _, err := json.Marshal(f.Artifacts); err != nil {
				t.Fatalf("artifacts do not encode: %v", err)
			}
		})
	}
}

func TestDecodeFrameRefusesWhatIsNotAFrame(t *testing.T) {
	cases := map[string]string{
		"not json":                    `this is not a frame`,
		"an array":                    `[{"kind":"task"}]`,
		"a json-rpc envelope":         `{"jsonrpc":"2.0","method":"x","params":{"kind":"task"}}`,
		"unknown member":              `{"kind":"status-update","taskId":"t","status":{"state":"working"},"surprise":1}`,
		"unknown nested member":       `{"kind":"task","id":"t","status":{"state":"working"},"artifacts":[{"artifactId":"a","parts":[],"extra":1}]}`,
		"unknown kind":                `{"kind":"message","id":"t"}`,
		"no kind":                     `{"id":"task-7","status":{"state":"completed"}}`,
		"two values":                  `{"kind":"status-update","taskId":"t","status":{"state":"working"}} {"kind":"task","id":"t","status":{"state":"done"}}`,
		"trailing brace":              `{"kind":"status-update","taskId":"t","status":{"state":"working"}}}`,
		"trailing garbage":            `{"kind":"status-update","taskId":"t","status":{"state":"working"}} done!`,
		"unknown state":               `{"kind":"status-update","taskId":"t","status":{"state":"paused-forever"}}`,
		"task without id":             `{"kind":"task","status":{"state":"completed"}}`,
		"task without status":         `{"kind":"task","id":"t"}`,
		"update without task":         `{"kind":"status-update","status":{"state":"working"}}`,
		"status update no status":     `{"kind":"status-update","taskId":"t"}`,
		"artifact update no artifact": `{"kind":"artifact-update","taskId":"t"}`,
		"unknown part kind":           `{"kind":"status-update","taskId":"t","status":{"state":"working","message":{"role":"agent","parts":[{"kind":"odd"}]}}}`,
		"task id too long":            `{"kind":"status-update","taskId":"` + strings.Repeat("a", MaxTaskIDLen+1) + `","status":{"state":"working"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeFrame([]byte(body))
			if !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("err = %v, want ErrInvalidFrame", err)
			}
			if strings.Contains(err.Error(), "surprise") || strings.Contains(err.Error(), "paused-forever") {
				t.Fatalf("the error echoes the peer's text: %v", err)
			}
		})
	}
}
