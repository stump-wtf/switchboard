// Governing: ADR-0021 (A2A task-delegation transport), SPEC-0019 REQ "PushNotificationConfig CRUD",
// REQ "Webhook Target Validation (SSRF Guard)", REQ "Capability Gate", REQ "Database Operation
// Standards", SPEC-0018 REQ "Error Handling Standards".
//
// The four PushNotificationConfig CRUD methods of the A2A task surface: one endpoint registers the
// webhook switchboard POSTs task updates to, and reads back what it registered. The method names
// follow the protocol release the published cards pin (0.3.0, internal/web/agentcard.go):
// tasks/pushNotificationConfig/set|get|list|delete, which the current specification maps onto the
// Create/Get/List/DeleteTaskPushNotificationConfig operations.
//
// Every operation resolves the referenced task's todo through the store's endpoint-scoped
// get-by-id and enforces the endpoint's queue scope on it the way message/send does, so a config
// can only be managed for work the endpoint can actually see. Writes run through the store's
// single-transaction path: the config row and its audit row commit together (SPEC-0019 REQ
// "Database Operation Standards"), and Create rides a per-endpoint token bucket bounding
// registered-webhook volume, mirroring message/send's task-creation limiter.
//
// The capability gate reads exactly what the persona's Agent Card advertises: the well-known card
// route (internal/web/agentcard.go) projects persona.DeriveCapabilities over the persona's verb
// subset, and the gate resolves the same subset from the authenticated endpoint — a
// persona-scoped endpoint resolves its persona through the owning human, an agent-level endpoint
// falls back to the verbs it vends itself — and derives over it. A persona whose card does not
// advertise capabilities.pushNotifications is answered with PushNotificationNotSupportedError
// (-32003) on all four methods until the delivery worker is wired (SPEC-0019 REQ "Capability
// Gate").
//
// The webhook target URL is SSRF-validated through the shared guard the notify hooks and the agent
// relay ride (push.Validator) before it is persisted, and every params member is decoded under the
// stricter 8 KiB body bound these methods carry (the router already caps the whole request at
// 256 KiB).
package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/stump-wtf/switchboard/internal/persona"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// The four push-config CRUD method names, in the {category}/{action} shape the protocol release the
// published cards pin uses (tasks/pushNotificationConfig/set|get|list|delete).
const (
	// MethodTaskPushConfigSet registers (creates) a push-notification config for a task.
	MethodTaskPushConfigSet = "tasks/pushNotificationConfig/set"
	// MethodTaskPushConfigGet reads one config — or the task's current one — back.
	MethodTaskPushConfigGet = "tasks/pushNotificationConfig/get"
	// MethodTaskPushConfigList reads every config a task carries.
	MethodTaskPushConfigList = "tasks/pushNotificationConfig/list"
	// MethodTaskPushConfigDelete removes one config; idempotent.
	MethodTaskPushConfigDelete = "tasks/pushNotificationConfig/delete"
)

// maxPushBodyBytes bounds the params member of the four push-config CRUD calls at 8 KiB (SPEC-0019
// REQ "Request Body Size Limits"). The router's limitBody middleware already caps the whole request
// at 256 KiB before dispatch; these methods tighten that to 8 KiB for the small structured config
// object by reading the raw params back through http.MaxBytesReader before JSON decoding, so an
// oversized params member is refused with the request-too-large shape rather than a parse error.
const maxPushBodyBytes = 8 << 10

// maxPushURLLen bounds the webhook target URL at 2048 bytes, matching the card-URL bound the
// discovery surface carries (MaxCardURLLen) so a registered webhook target cannot park an
// unbounded string on the todo.
const maxPushURLLen = 2048

// PushCRUDStore is the slice of the store the push-config CRUD handlers need; *store.Store satisfies
// it. GetTodo is the endpoint-scoped get-by-id the task RPCs ride; the four push-config methods are
// the SPEC-0019 storage surface; GetPersona resolves the persona the capability gate derives
// capabilities from.
type PushCRUDStore interface {
	GetTodo(ctx context.Context, endpointID, id string) (store.Todo, error)
	CreatePushConfig(ctx context.Context, endpointID, taskID, url, token string, auth []byte) (store.PushConfig, error)
	GetPushConfig(ctx context.Context, id, taskID string) (store.PushConfig, error)
	ListPushConfigs(ctx context.Context, taskID string) ([]store.PushConfig, error)
	DeletePushConfig(ctx context.Context, endpointID, id, taskID string) error
	GetPersona(ctx context.Context, id, ownerHumanID string) (store.Persona, error)
}

// PushCRUD bundles the four push-config CRUD handlers with the dependencies they share: the store
// slice they read and write through, the SSRF guard every registered URL passes, the per-endpoint
// limiter bounding registered-webhook volume on Create, and the capability derivation the gate
// reads. The derivation is a field so a test can install one that advertises push notifications
// while production stays on persona.DeriveCapabilities — the same seam SendLimiter.SetClock gives
// the clock.
type PushCRUD struct {
	store   PushCRUDStore
	log     *slog.Logger
	guard   *push.Validator
	limiter *SendLimiter
	derive  func(verbSubset []string) persona.Capabilities
}

// NewPushCRUD builds the four push-config CRUD handlers over the shared dependencies. The guard is
// the same push.Validator instance the notify hooks and the agent relay ride, so a registered
// webhook URL passes exactly the checks those paths enforce; the limiter is a dedicated per-endpoint
// bucket sized by the same SWITCHBOARD_A2A_SEND_RPS / SWITCHBOARD_A2A_SEND_BURST knobs that size the
// task-creation bucket.
func NewPushCRUD(st PushCRUDStore, log *slog.Logger, guard *push.Validator, limiter *SendLimiter) *PushCRUD {
	return &PushCRUD{
		store:   st,
		log:     log,
		guard:   guard,
		limiter: limiter,
		derive:  persona.DeriveCapabilities,
	}
}

// Set implements tasks/pushNotificationConfig/set (CreateTaskPushNotificationConfig): register a
// push-notification config for a task. The params are the v0.3.0 TaskPushNotificationConfig
// container — the task id plus the config to register for it.
//
// The task is resolved through the endpoint-scoped GetTodo and its queue checked against the
// endpoint's scope the way message/send does, so a config can only be registered for work this
// endpoint can see. The URL passes the shared SSRF guard before it is persisted (fail-fast at
// registration), the call rides the per-endpoint token bucket, and the write commits with its audit
// row. A client-supplied config id is advisory: switchboard assigns the config id server-side (the
// store's uuid primary key), so the response always carries the server-assigned id.
func (p *PushCRUD) Set(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, rq rpcRequest) (any, error) {
	ctx := r.Context()
	if err := p.gatePush(ctx, ep, MethodTaskPushConfigSet); err != nil {
		return nil, err
	}
	var req TaskPushNotificationConfig
	if err := decodePushParams(rq.Params, &req); err != nil {
		return nil, err
	}
	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "taskId is required"}
	}
	cfg := req.PushNotificationConfig
	url := strings.TrimSpace(cfg.URL)
	if url == "" {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "the push notification config requires a url"}
	}
	if len(url) > maxPushURLLen {
		return nil, &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("the push notification config url exceeds %d bytes", maxPushURLLen)}
	}
	token := cfg.Token
	if strings.ContainsAny(token, "\r\n") {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "the push notification config token must not contain line breaks"}
	}
	var auth []byte
	if trimmed := bytes.TrimSpace(cfg.Authentication); len(trimmed) > 0 {
		if !json.Valid(trimmed) {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "the authentication descriptor is not valid JSON"}
		}
		if trimmed[0] != '{' {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "the authentication descriptor must be a JSON object"}
		}
		auth = trimmed
	}

	todo, err := p.resolveTask(ctx, ep, taskID)
	if err != nil {
		return nil, err
	}

	// The per-endpoint token bucket. Rejections carry the rate-limit sentinel, which maps to the
	// stable -32000 code and an HTTP 429; the Warn line names the endpoint so the limit is
	// diagnosable apart from the surface's other 429s.
	if p.limiter != nil && !p.limiter.allow(ep.ID) {
		p.log.Warn("A2A push config create throttled", "slug", ep.Slug)
		return nil, fmt.Errorf("%s: endpoint %s: %w", MethodTaskPushConfigSet, ep.Slug, ErrRateLimited)
	}

	// The SSRF guard validates the target before the row exists, so a bad URL fails the call fast
	// and is never persisted (SPEC-0019's fail-fast-at-registration rule).
	if p.guard != nil {
		if err := p.guard.Validate(ctx, url); err != nil {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "push notification config url rejected: " + push.PublicReason(err)}
		}
	}

	stored, err := p.store.CreatePushConfig(ctx, ep.ID, todo.ID, url, token, auth)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrTaskNotFound
		}
		return nil, fmt.Errorf("%s: create push config: %w", MethodTaskPushConfigSet, err)
	}
	return TaskPushNotificationConfig{
		TaskID:                 stored.TaskID,
		PushNotificationConfig: pushConfigToWire(stored),
	}, nil
}

// Get implements tasks/pushNotificationConfig/get (GetTaskPushNotificationConfig): read one config
// back, scoped to its task. The params are the v0.3.0 GetTaskPushNotificationConfigParams: the task
// id rides in TaskIdParams' id member, and the optional pushNotificationConfigId narrows the read to
// one config.
//
// With a config id the read is that exact config; without one it is the task's current config —
// the most recently registered, which is what ListPushConfigs' newest-first order puts first. A task
// the endpoint does not own is indistinguishable from one that does not exist (the store's
// endpoint-scoped GetTodo posture), rejecting exactly as GetTask would and leaking no config detail.
func (p *PushCRUD) Get(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, rq rpcRequest) (any, error) {
	ctx := r.Context()
	if err := p.gatePush(ctx, ep, MethodTaskPushConfigGet); err != nil {
		return nil, err
	}
	var req pushConfigGetParams
	if err := decodePushParams(rq.Params, &req); err != nil {
		return nil, err
	}
	todo, err := p.resolveTask(ctx, ep, req.TaskID)
	if err != nil {
		return nil, err
	}
	if cfgID := strings.TrimSpace(req.PushNotificationConfigID); cfgID != "" {
		stored, err := p.store.GetPushConfig(ctx, cfgID, todo.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, &RPCError{Code: CodeTaskNotFound, Message: "push notification config not found"}
			}
			return nil, fmt.Errorf("%s: get push config: %w", MethodTaskPushConfigGet, err)
		}
		return TaskPushNotificationConfig{
			TaskID:                 todo.ID,
			PushNotificationConfig: pushConfigToWire(stored),
		}, nil
	}
	// No config id: the task's current config — the most recently registered one.
	list, err := p.store.ListPushConfigs(ctx, todo.ID)
	if err != nil {
		return nil, fmt.Errorf("%s: list push configs: %w", MethodTaskPushConfigGet, err)
	}
	if len(list) == 0 {
		return nil, &RPCError{Code: CodeTaskNotFound, Message: "no push notification config is registered for this task"}
	}
	return TaskPushNotificationConfig{
		TaskID:                 todo.ID,
		PushNotificationConfig: pushConfigToWire(list[0]),
	}, nil
}

// List implements tasks/pushNotificationConfig/list (ListTaskPushNotificationConfigs): read every
// config a task carries, newest first. The params are the v0.3.0 ListTaskPushNotificationConfigParams
// — the bare TaskIdParams shape. An empty result is an empty array, never null.
func (p *PushCRUD) List(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, rq rpcRequest) (any, error) {
	ctx := r.Context()
	if err := p.gatePush(ctx, ep, MethodTaskPushConfigList); err != nil {
		return nil, err
	}
	var req pushConfigListParams
	if err := decodePushParams(rq.Params, &req); err != nil {
		return nil, err
	}
	todo, err := p.resolveTask(ctx, ep, req.TaskID)
	if err != nil {
		return nil, err
	}
	stored, err := p.store.ListPushConfigs(ctx, todo.ID)
	if err != nil {
		return nil, fmt.Errorf("%s: list push configs: %w", MethodTaskPushConfigList, err)
	}
	out := make([]TaskPushNotificationConfig, 0, len(stored))
	for _, c := range stored {
		out = append(out, TaskPushNotificationConfig{
			TaskID:                 todo.ID,
			PushNotificationConfig: pushConfigToWire(c),
		})
	}
	return out, nil
}

// Delete implements tasks/pushNotificationConfig/delete (DeleteTaskPushNotificationConfig): remove
// one config from a task. The params are the v0.3.0 DeleteTaskPushNotificationConfigParams: the task
// id rides in TaskIdParams' id member and pushNotificationConfigId names the config to remove.
//
// Delete is idempotent: the store's delete returns nil for an id that matches no row (already
// deleted, or never existed), so the second call for the same config id succeeds. The result is the
// JSON literal null on success, matching the protocol's response shape.
func (p *PushCRUD) Delete(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, rq rpcRequest) (any, error) {
	ctx := r.Context()
	if err := p.gatePush(ctx, ep, MethodTaskPushConfigDelete); err != nil {
		return nil, err
	}
	var req pushConfigDeleteParams
	if err := decodePushParams(rq.Params, &req); err != nil {
		return nil, err
	}
	todo, err := p.resolveTask(ctx, ep, req.TaskID)
	if err != nil {
		return nil, err
	}
	cfgID := strings.TrimSpace(req.PushNotificationConfigID)
	if cfgID == "" {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "pushNotificationConfigId is required"}
	}
	if err := p.store.DeletePushConfig(ctx, ep.ID, cfgID, todo.ID); err != nil {
		return nil, fmt.Errorf("%s: delete push config: %w", MethodTaskPushConfigDelete, err)
	}
	return json.RawMessage("null"), nil
}

// TaskPushNotificationConfig is the v0.3.0 container associating a push-notification config with its
// task: the params shape of tasks/pushNotificationConfig/set and the result shape of set and get. It
// wraps the package's PushNotificationConfig (internal/a2a/send.go), which carries the config's id,
// url, token, and authentication descriptor.
type TaskPushNotificationConfig struct {
	TaskID                 string                 `json:"taskId"`
	PushNotificationConfig PushNotificationConfig `json:"pushNotificationConfig"`
}

// pushConfigGetParams is the params member of tasks/pushNotificationConfig/get: the v0.3.0
// GetTaskPushNotificationConfigParams, which extends TaskIdParams with the optional
// pushNotificationConfigId. The task id rides in TaskIdParams' id member.
type pushConfigGetParams struct {
	TaskID                   string          `json:"id"`
	Metadata                 json.RawMessage `json:"metadata,omitempty"`
	PushNotificationConfigID string          `json:"pushNotificationConfigId,omitempty"`
}

// pushConfigListParams is the params member of tasks/pushNotificationConfig/list: the v0.3.0
// ListTaskPushNotificationConfigParams, the bare TaskIdParams shape.
type pushConfigListParams struct {
	TaskID   string          `json:"id"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// pushConfigDeleteParams is the params member of tasks/pushNotificationConfig/delete: the v0.3.0
// DeleteTaskPushNotificationConfigParams, which extends TaskIdParams with the required
// pushNotificationConfigId.
type pushConfigDeleteParams struct {
	TaskID                   string          `json:"id"`
	Metadata                 json.RawMessage `json:"metadata,omitempty"`
	PushNotificationConfigID string          `json:"pushNotificationConfigId"`
}

// gatePush resolves the capabilities the endpoint's persona card advertises and reports whether the
// push-config operations are open. The derivation is the shared one the well-known card route
// projects (internal/web/agentcard.go calls persona.DeriveCapabilities over the persona's verb
// subset), so the gate reads exactly the flag the card publishes and the two can never disagree.
//
// Persona resolution decision: a persona-scoped endpoint (PersonaID set) resolves its persona
// through the owning human with the owner-scoped GetPersona and derives over the persona's verb
// subset — the identical input the card derives skills from. An agent-level endpoint (PersonaID
// empty) has no persona card to read, so the derivation falls back to the endpoint's own vended
// verbs (ScopeVerbs), the closest thing to a card it has. A persona row that no longer resolves
// (deleted after the endpoint was vended) falls back the same way rather than failing the call: the
// endpoint still authenticates, and its scope is still enforced.
func (p *PushCRUD) gatePush(ctx context.Context, ep store.AuthEndpoint, method string) error {
	verbSubset := ep.ScopeVerbs
	if ep.PersonaID != "" {
		pers, err := p.store.GetPersona(ctx, ep.PersonaID, ep.OwnerHumanID)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("%s: resolve persona: %w", method, err)
			}
			// The persona row is gone: the endpoint's own vended verbs are the closest
			// remaining truth about what it can do, so the derivation falls back to them.
		} else {
			verbSubset = pers.VerbSubset
		}
	}
	derive := p.derive
	if derive == nil {
		derive = persona.DeriveCapabilities
	}
	if caps := derive(verbSubset); !caps.PushNotifications {
		return fmt.Errorf("%s: %w", method, ErrPushNotificationNotSupported)
	}
	return nil
}

// resolveTask resolves the todo a push-config call references and enforces the endpoint's queue
// scope on it, mirroring message/send's boundary check: a todo the endpoint does not own is
// indistinguishable from one that does not exist (ErrTaskNotFound, the way GetTask rejects), and a
// todo whose queue sits outside the endpoint's scope is forbidden.
func (p *PushCRUD) resolveTask(ctx context.Context, ep store.AuthEndpoint, taskID string) (store.Todo, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return store.Todo{}, &RPCError{Code: CodeInvalidParams, Message: "the task id is required"}
	}
	todo, err := p.store.GetTodo(ctx, ep.ID, taskID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Todo{}, ErrTaskNotFound
		}
		return store.Todo{}, fmt.Errorf("push config: get todo: %w", err)
	}
	if !hasScopeList(ep.ScopeQueues, todo.Queue) {
		return store.Todo{}, &RPCError{Code: CodeInvalidRequest, Message: "forbidden: queue " + todo.Queue + " is not in this endpoint's scope"}
	}
	return todo, nil
}

// decodePushParams decodes the params member of a push-config CRUD call through http.MaxBytesReader
// under the stricter 8 KiB bound these methods carry (SPEC-0019 REQ "Request Body Size Limits"): the
// router's middleware already caps the whole request at 256 KiB, and these methods tighten that to
// 8 KiB for the small structured config object by reading the raw params through
// http.MaxBytesReader before JSON decoding. An oversized params member is refused with the
// request-too-large shape rather than a parse error. Absent params decode to the zero value.
func decodePushParams(params json.RawMessage, dst any) error {
	r := http.MaxBytesReader(nil, io.NopCloser(bytes.NewReader(params)), maxPushBodyBytes)
	raw, err := io.ReadAll(r)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return &RPCError{Code: CodeInvalidRequest, Message: "request body too large: push notification config calls are bounded at 8 KiB"}
		}
		return &RPCError{Code: CodeInvalidParams, Message: "could not read params"}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &RPCError{Code: CodeInvalidParams, Message: "invalid params: " + err.Error()}
	}
	return nil
}

// pushConfigToWire translates a stored push config onto its A2A wire shape: the server-assigned id
// and task id ride verbatim, an absent token or authentication descriptor is omitted (the store
// persists both as NULL when the caller supplied none), and the authentication descriptor is carried
// through as raw JSON untouched — the delivery story interprets it.
func pushConfigToWire(c store.PushConfig) PushNotificationConfig {
	w := PushNotificationConfig{
		ID:             c.ID,
		TaskID:         c.TaskID,
		URL:            c.URL,
		Authentication: json.RawMessage(c.Authentication),
	}
	if c.Token != nil {
		w.Token = *c.Token
	}
	return w
}
