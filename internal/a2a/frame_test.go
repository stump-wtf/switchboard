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
