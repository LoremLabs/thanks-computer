// Package chat is the chassis-owned `ai://chat` exec dispatch surface.
//
// Like chassis/compute and chassis/egress, it is a thin registry: backends
// (OpenRouter, future OpenAI-direct, Anthropic-direct, local-vllm) self-
// register via init() in their subpackages; the chassis activates one with
// a blank import. Per-call selection is handled by Resolve.
//
// **Boundary of trust.** The chassis owns three concerns that raw HTTP
// wouldn't enforce:
//
//   - Secret materialization. RequiredSecrets() declares which standardized
//     names (OPENROUTER_KEY, OPENAI_KEY, …) a backend needs; the ExecAI
//     handler materializes them through the same per-tenant store + audit
//     counter every other op uses (with an optional env-var fallback gated
//     by AIChatEnvFallback for developer-machine convenience).
//   - Cleartext containment. Cleartext rides only in the *secrets.SecretBag
//     passed to Run; the bag panics on every standard encoder, so it cannot
//     reach trace, log, mock, or continuation by construction.
//   - Fuel + trace. Chat ops pay the standard 25-fuel EXEC + 100-fuel
//     per-secret charge — chassis-owned infrastructure cost. Token counts
//     are recorded in the trace event and `_txc.chat.tokens` envelope
//     metadata, NOT charged to fuel: tokens are provider compute, and
//     conflating them with the chassis's per-request meter would distort
//     the bound. USD-denominated cost reporting (deferred) sources from
//     token counts × per-model pricing, not from fuel.
//
// **Tools, without a loop.** A request may offer tool definitions
// (tools.go) and a response carries the calls the model made; a backend
// that takes them implements ToolCapable. The chassis never runs a call:
// the stack that made the request dispatches each one (`cap://`, usually)
// and sends the results back as `tool` messages on its next request. That
// keeps every call decided at the gateway, visible as its own step, and
// able to end a run (a hold). The dialect a backend speaks lives beside it
// (chat/openaicompat for the OpenAI-compatible endpoints).
//
// **Still deliberately absent.** Capability-matched routing across several
// backends (Resolve is provider-override-or-first-registered); a
// sophisticated retry policy (one retry on 5xx + network); raw `{{!@field}}`
// template insertion (rejected with a clear error). Each belongs to its own
// focused change.
package chat

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/loremlabs/thanks-computer/chassis/secrets"
)

// Backend is the chassis-facing interface every chat backend implements.
//
// Lifecycle: backends are registered by name via Register() in an init();
// the chassis Opens one at startup per Config; the resolved Backend is
// then long-lived across requests (Run is called once per ai://chat EXEC).
//
// Run must be safe for concurrent use — the chassis dispatches multiple
// chat ops in parallel when WHEN/EMIT fan-out hits the same backend.
type Backend interface {
	// Name returns the registered name (must match the Register key).
	Name() string

	// Capabilities returns descriptive labels recorded on the trace event
	// for observability. v1 does NOT match against these for routing;
	// capability-superset selection across multiple backends is its own
	// follow-up PR.
	Capabilities() []string

	// RequiredSecrets are the standardized secret names this backend
	// needs to function. ExecAI materializes them automatically from the
	// per-tenant secret store at backend-selection time (with optional
	// env-var fallback) and passes the cleartext via the SecretBag.
	// E.g., the OpenRouter backend returns []string{"OPENROUTER_KEY"};
	// a self-hosted backend that needs URL + auth might return both.
	RequiredSecrets() []string

	// Run executes one chat completion. The secrets bag carries
	// cleartext for every name in RequiredSecrets(); the implementation
	// reads via bag.Get(name) and uses the cleartext only in local
	// variables — never on the Backend struct, never on context, never
	// in trace fields, never in logs. See the package godoc for the
	// five leak-prevention guards.
	Run(ctx context.Context, req Request, bag *secrets.SecretBag) (Response, error)
}

// Config carries chat-package construction options resolved from chassis
// config. Backends extend it with their own fields without breaking
// existing callers (same convention as compute.EngineConfig and
// egress.Config).
type Config struct {
	// HTTPClient is the chassis-owned http.Client (constructed in
	// processor.New with egress.DialControl + otelhttp wrapping). Every
	// outbound HTTPS call from a backend MUST use this client so the
	// configured egress Guard applies. Backends never construct their
	// own transport.
	HTTPClient *http.Client
}

// Constructor builds a Backend from resolved config.
type Constructor func(Config) (Backend, error)

// --- request / response ---

// Request is the chassis-normalized chat completion request. The handler
// decodes op.Meta (WITH-clause materialization) into this shape and the
// backend translates to its on-wire format (OpenAI-compatible for the v1
// backend).
type Request struct {
	// Messages is the conversation. Either authored by hand via
	// WITH messages = [...], or built by the handler from
	// WITH system = "..." + WITH prompt = "..." after template render.
	Messages []Message `json:"messages"`

	// Schema, when non-nil, triggers structured-output mode. The handler
	// validates the model's response against this schema after the call;
	// failure populates `chat.error` in the response envelope. Repair
	// semantics (distinguishing "ok" / "repaired" / "failed") is deferred
	// to a follow-up; v1 is binary ok-or-failed.
	Schema json.RawMessage `json:"schema,omitempty"`

	// Model is the resolved model identifier handed to the provider.
	// v1: WITH model = "..." is passed through verbatim; if unset, the
	// backend picks its default.
	Model string `json:"model,omitempty"`

	// Limits scopes the per-call work the backend is allowed to do.
	Limits Limits `json:"limits"`

	// Intent is a trace-only label authors can stamp for diagnosability
	// (e.g. "classify_support_ticket"). Not sent on the wire.
	Intent string `json:"intent,omitempty"`

	// CacheKey, when set, is handed to providers that take a prompt cache
	// key (OpenAI's `prompt_cache_key`), so calls from one run that share
	// a prefix land in the same provider-side cache. Optional; a backend
	// whose provider has no such field ignores it. Never read by the
	// chassis itself.
	CacheKey string `json:"cache_key,omitempty"`

	// Tools are the definitions the model is offered (tools.go). Empty
	// means a plain chat call, whose wire body is unchanged from before
	// tools existed. A backend that does not implement ToolCapable is
	// refused a request with tools before anything is sent.
	Tools []Tool `json:"tools,omitempty"`
	// ToolChoice is "auto" (the default when tools are offered), "none",
	// "required", or the name of one offered tool to force. Ignored
	// without Tools.
	ToolChoice string `json:"tool_choice,omitempty"`
	// Parallel, when set, asks the model for several calls per answer
	// (true) or at most one (false). Nil leaves it to the model.
	Parallel *bool `json:"parallel,omitempty"`
	// Strict is "off" (the default), "prefer" or "require": whether the
	// provider should decode tool arguments (and a schema answer) with
	// its strict grammar. "prefer" falls back to ordinary decoding where
	// strict cannot be honoured; "require" refuses the request instead.
	Strict string `json:"strict,omitempty"`
	// Reasoning is how much a reasoning model thinks before it answers:
	// "none", "minimal", "low", "medium" or "high". Empty leaves it to the
	// model's default, and nothing is sent. It exists because some models
	// refuse a combination at their default: OpenAI's GPT-6 family answers
	// a /v1/chat/completions request that offers function tools with HTTP
	// 400 unless reasoning is "none". A backend whose provider has no such
	// field ignores it.
	Reasoning string `json:"reasoning,omitempty"`
	// API names which of a provider's endpoints the call uses, when it has
	// more than one. Empty is the backend's first and oldest (OpenAI's
	// /v1/chat/completions), and the request is then byte for byte what it
	// always was. "responses" is OpenAI's /v1/responses, where the GPT-6
	// family takes function tools together with reasoning. A backend that
	// does not implement APICapable is refused a request that names one.
	API string `json:"api,omitempty"`
}

// Message is one turn in the conversation, in the chassis's neutral shape.
// A backend translates it to its provider's wire form; the JSON tags here
// are what a rule writes in `WITH messages` and what the envelope's
// `message` carries back. Content is always a string: see UnmarshalJSON
// (message.go) for what a tool message may carry.
type Message struct {
	Role    string `json:"role"` // "system" | "user" | "assistant" | "tool"
	Content string `json:"content"`
	Name    string `json:"name,omitempty"`
	// ToolCalls are the calls an assistant turn made.
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// ToolCallID, on a tool turn, names the call this message answers.
	ToolCallID string `json:"tool_call_id,omitempty"`
	// IsError, on a tool turn, marks a failed call. Providers with an error
	// flag receive it; the rest receive the content alone, which should
	// then say what failed.
	IsError bool `json:"is_error,omitempty"`
}

// Limits caps per-call work. Zero values mean "backend default."
type Limits struct {
	TimeoutMs  int     `json:"timeout_ms,omitempty"`
	MaxCostUSD float64 `json:"max_cost_usd,omitempty"`
}

// Response is the chassis-normalized chat completion result. Backends
// translate the provider's on-wire shape into this struct.
type Response struct {
	// Text is the assistant's message content; empty when the answer is
	// tool calls alone.
	Text string `json:"text"`

	// ToolCalls are the calls the model made, in the neutral shape, with
	// Arguments or Raw filled by the backend. Problem and Binding are the
	// handler's to set. Empty on a plain answer.
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// Finish says how the answer ended (FinishStop, FinishToolCalls, ...),
	// or "" when the provider did not say.
	Finish string `json:"finish,omitempty"`
	// ResponseID is the provider's id for the response, when it gave one.
	ResponseID string `json:"response_id,omitempty"`
	// SchemaMode says how a schema call was sent, when the backend reports
	// it: "json_schema" (the provider decoded strictly against the schema)
	// or "json_object" (JSON mode: well-formed JSON, the schema checked by
	// the chassis). Empty when no schema was sent, or the backend does not
	// say.
	SchemaMode string `json:"schema_mode,omitempty"`

	// SchemaValidated, when non-nil, is the schema-validated payload
	// (Text parsed as JSON against Request.Schema). Present when
	// Request.Schema was set AND validation succeeded.
	SchemaValidated json.RawMessage `json:"schema_validated_payload,omitempty"`

	// Provider, Model are observability fields surfaced in the trace
	// event and the response envelope.
	Provider string `json:"provider"`
	Model    string `json:"model"`

	// TokensIn, TokensOut are reported by the provider. Recorded in
	// trace + `_txc.chat.tokens` metadata; NEVER charged to the chassis
	// fuel meter (provider compute is a separate dimension; see the
	// package godoc).
	TokensIn  int64 `json:"tokens_in"`
	TokensOut int64 `json:"tokens_out"`

	// TokensCached is the part of TokensIn the provider served from its
	// prefix cache; TokensReasoning is the part of TokensOut a reasoning
	// model spent thinking before it answered. Both are observability
	// only, zero when the provider does not report them, and NEVER
	// charged to the chassis fuel meter (same rationale as TokensIn /
	// TokensOut).
	TokensCached    int64 `json:"tokens_cached"`
	TokensReasoning int64 `json:"tokens_reasoning"`

	// LatencyMS is wall-clock from request build to response parse.
	LatencyMS int64 `json:"latency_ms"`

	// Retries is the count of provider retries the backend performed
	// (0 if the first attempt succeeded).
	Retries int `json:"retries"`
}
