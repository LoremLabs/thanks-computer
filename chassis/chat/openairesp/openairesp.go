// Package openairesp is the request and response dialect of OpenAI's
// Responses endpoint (/v1/responses), beside chat/openaicompat, which is the
// Chat Completions one.
//
// Why a second dialect. On Chat Completions, OpenAI's GPT-6 family takes
// function tools only with reasoning off, and gpt-6.2-sol cannot turn it
// off. On Responses, tools and reasoning go together. The two endpoints
// carry the same ideas in different shapes:
//
//   - a conversation is a list of typed ITEMS, not messages: a message, a
//     function_call (with a call_id), a function_call_output (naming that
//     call_id), a reasoning item;
//   - a tool definition is flat ({type, name, parameters, strict}), not
//     nested under `function`;
//   - a structured answer is asked with `text.format`, not response_format;
//   - there is no finish_reason: the model stopped to call tools when the
//     output holds function_call items.
//
// This package is pure: a body from a chat.Request, a chat.Response from a
// body. The backend (chat/openai) does the HTTP.
//
// Reasoning items. A reasoning model's turn that calls tools may carry a
// reasoning item with an encrypted blob. Sent back before that turn's
// function_call items on the next request, it spares the model reasoning
// again. It is optional: asked on 2026-12-12, both gpt-6-luna and
// gpt-6.2-sol accepted a turn replayed as bare function_call items, with no
// reasoning item and no item ids, and reasoned afresh. So BuildBody writes
// a tool turn that way unless the caller hands it that turn's raw items
// (`stored`), which it then sends verbatim and in order. A blob the
// provider cannot use is dropped by it silently (another model, a changed
// prefix on GPT-6.2) and reported in `input_transformations`; only a blob
// it cannot decrypt is refused (HTTP 400, invalid_encrypted_content).
//
// Nothing is kept at the provider: every request says `store: false`.
package openairesp

import (
	"encoding/json"
	"strings"

	"github.com/loremlabs/thanks-computer/chassis/chat"
	"github.com/loremlabs/thanks-computer/chassis/chat/openaicompat"
)

// strictOpts is what strict decoding means here, in openaicompat's terms:
// a tool may carry `strict`, and a schema answer may be json_schema. It lets
// this package reuse openaicompat's ApplyStrict, SchemaMode and JSONMode.
var strictOpts = openaicompat.Options{JSONMode: true, ToolStrictField: true, JSONSchemaFormat: true}

func strictOn(req chat.Request) bool {
	return req.Strict == chat.StrictPrefer || req.Strict == chat.StrictRequire
}

// BuildBody renders the /v1/responses request body for model.
//
// stored maps the index of an assistant turn in req.Messages to that
// turn's raw output items (a JSON array, as ParseResponse returned it): the
// items are sent in the turn's place, verbatim. A turn with no entry is
// translated from the message. Nil is the stateless form.
func BuildBody(req chat.Request, model string, stored map[int]json.RawMessage) ([]byte, error) {
	input, err := wireInput(req.Messages, stored)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"model": model,
		"input": input,
		// Nothing is kept at the provider. The blob comes back in the
		// response either way; `include` is the documented way to ask.
		"store":   false,
		"include": []string{"reasoning.encrypted_content"},
	}
	// A schema call: json_schema when the request asks for strict decoding
	// and the schema qualifies; else JSON mode, under the same rule the
	// Chat Completions dialect applies (the messages must mention JSON).
	if strictOn(req) && len(req.Schema) > 0 {
		if s, _, serr := chat.MakeStrict(req.Schema); serr == nil {
			out["text"] = map[string]any{"format": map[string]any{
				"type": "json_schema", "name": "answer", "strict": true, "schema": s,
			}}
		}
	}
	if _, has := out["text"]; !has && openaicompat.JSONMode(req) {
		out["text"] = map[string]any{"format": map[string]string{"type": "json_object"}}
	}
	if req.CacheKey != "" {
		out["prompt_cache_key"] = req.CacheKey
	}
	if req.Reasoning != "" {
		out["reasoning"] = map[string]string{"effort": req.Reasoning}
	}
	if len(req.Tools) > 0 {
		out["tools"] = wireTools(req)
		if req.ToolChoice != "" {
			out["tool_choice"] = wireToolChoice(req.ToolChoice)
		}
		if req.Parallel != nil {
			out["parallel_tool_calls"] = *req.Parallel
		}
	}
	return marshal(out)
}

// marshal is json.Marshal without HTML escaping: a stored item must go back
// byte for byte, and the default encoder would rewrite <, > and & inside it.
func marshal(v any) ([]byte, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(b.String(), "\n")), nil
}

// wireInput turns the transcript into input items.
//
//   - A system, developer or user turn, and an assistant turn that is words
//     alone, is the easy message form {role, content}. `name` has no place
//     in it and is not sent.
//   - An assistant turn with calls is its stored raw items when the caller
//     has them; else its words as a message (when it has any) and one bare
//     function_call per call: call_id, name, arguments, and no item id.
//   - A tool turn is a function_call_output naming the call. The API has no
//     error flag there; the content says what failed.
//   - An assistant turn with no words and no calls says nothing and is left
//     out.
func wireInput(msgs []chat.Message, stored map[int]json.RawMessage) ([]any, error) {
	out := make([]any, 0, len(msgs))
	for i, m := range msgs {
		switch {
		case strings.EqualFold(m.Role, "tool"):
			out = append(out, map[string]any{"type": "function_call_output", "call_id": m.ToolCallID, "output": m.Content})
		case len(m.ToolCalls) > 0:
			if raw, ok := stored[i]; ok {
				var items []json.RawMessage
				if err := json.Unmarshal(raw, &items); err == nil && len(items) > 0 {
					for _, it := range items {
						out = append(out, it)
					}
					continue
				}
			}
			if m.Content != "" {
				out = append(out, map[string]any{"role": "assistant", "content": m.Content})
			}
			for _, c := range m.ToolCalls {
				out = append(out, map[string]any{
					"type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": openaicompat.ArgumentsText(c),
				})
			}
		case strings.EqualFold(m.Role, "assistant") && m.Content == "":
			// nothing to say
		default:
			out = append(out, map[string]any{"role": m.Role, "content": m.Content})
		}
	}
	return out, nil
}

// wireTools translates the offered definitions to the flat form. Binding is
// never sent. `strict` is ALWAYS written: left out, this endpoint rewrites
// the schema into strict mode by itself, and the model then fills every
// optional field (seen 2026-12-12: an optional boolean came back false). A
// tool is strict only when the request asked for strict decoding and its
// schema qualifies; then it carries its strict schema.
func wireTools(req chat.Request) []any {
	out := make([]any, 0, len(req.Tools))
	for _, t := range req.Tools {
		def := map[string]any{"type": "function", "name": t.Name, "parameters": t.Parameters, "strict": false}
		if t.Description != "" {
			def["description"] = t.Description
		}
		if strictOn(req) {
			if s, _, err := chat.MakeStrict(t.Parameters); err == nil {
				def["parameters"] = s
				def["strict"] = true
			}
		}
		out = append(out, def)
	}
	return out
}

// wireToolChoice is "auto", "none" or "required" as a string, and any other
// value as the object that forces that one tool.
func wireToolChoice(choice string) any {
	switch choice {
	case chat.ToolChoiceAuto, chat.ToolChoiceNone, chat.ToolChoiceRequired:
		return choice
	}
	return map[string]string{"type": "function", "name": choice}
}

// Parsed is a response read: the neutral answer, and the two things only
// this endpoint has. Output and Dropped never go on a chat.Response: the
// raw items hold the encrypted reasoning, which is the backend's to keep
// and nobody else's to see.
type Parsed struct {
	Response chat.Response
	// Output is the response's raw `output` array, verbatim: what to send
	// back in this turn's place on a later request.
	Output json.RawMessage
	// Dropped counts the reasoning items the provider removed from THIS
	// request's input (input_transformations): a blob for another model, or
	// after a changed prefix.
	Dropped int
}

// ParseResponse decodes a /v1/responses body into the neutral Response.
// Token counts are 0 when the provider omits usage. An empty or malformed
// body is a ProviderParseError, and so is a response whose status is
// `failed` (the reason is the provider's message).
func ParseResponse(body []byte, provider, model string, latencyMS int64, retries int) (Parsed, error) {
	partial := Parsed{Response: chat.Response{Provider: provider, Model: model, LatencyMS: latencyMS, Retries: retries}}
	if len(body) == 0 {
		return partial, &chat.ProviderParseError{Reason: "empty body", BodyLen: 0}
	}
	var raw struct {
		ID                string `json:"id"`
		Model             string `json:"model"`
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Output json.RawMessage `json:"output"`
		Usage  struct {
			InputTokens        int64 `json:"input_tokens"`
			OutputTokens       int64 `json:"output_tokens"`
			InputTokensDetails struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputTokensDetails struct {
				ReasoningTokens int64 `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
		InputTransformations []struct {
			Action string `json:"action"`
			Type   string `json:"type"`
		} `json:"input_transformations"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return partial, &chat.ProviderParseError{Reason: err.Error(), BodyLen: len(body)}
	}
	if raw.Status == "failed" {
		reason := "the response failed"
		if raw.Error != nil && raw.Error.Message != "" {
			reason = raw.Error.Message
		}
		return partial, &chat.ProviderParseError{Reason: reason, BodyLen: len(body)}
	}

	var items []struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Content   []struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Refusal string `json:"refusal"`
		} `json:"content"`
	}
	if len(raw.Output) > 0 {
		if err := json.Unmarshal(raw.Output, &items); err != nil {
			return partial, &chat.ProviderParseError{Reason: "output: " + err.Error(), BodyLen: len(body)}
		}
	}
	if raw.Status == "" && len(items) == 0 {
		return partial, &chat.ProviderParseError{Reason: "no status and no output", BodyLen: len(body)}
	}

	out := chat.Response{
		ResponseID:      raw.ID,
		Provider:        provider,
		Model:           model,
		TokensIn:        raw.Usage.InputTokens,
		TokensOut:       raw.Usage.OutputTokens,
		TokensCached:    raw.Usage.InputTokensDetails.CachedTokens,
		TokensReasoning: raw.Usage.OutputTokensDetails.ReasoningTokens,
		LatencyMS:       latencyMS,
		Retries:         retries,
	}
	if raw.Model != "" {
		out.Model = raw.Model
	}
	var text strings.Builder
	refused := false
	for _, it := range items {
		switch it.Type {
		case "message":
			for _, p := range it.Content {
				switch p.Type {
				case "output_text":
					text.WriteString(p.Text)
				case "refusal":
					refused = true
					if text.Len() == 0 {
						text.WriteString(p.Refusal)
					}
				}
			}
		case "function_call":
			args, rawArgs := openaicompat.ParseArguments(it.Arguments)
			out.ToolCalls = append(out.ToolCalls, chat.ToolCall{ID: it.CallID, Name: it.Name, Arguments: args, Raw: rawArgs})
		}
	}
	out.Text = text.String()

	// There is no finish_reason here. An answer cut short is said first, so
	// its calls are marked truncated and never run; then a refusal; then
	// "it stopped to call tools"; else it stopped.
	incomplete := ""
	if raw.IncompleteDetails != nil {
		incomplete = raw.IncompleteDetails.Reason
	}
	switch {
	case raw.Status == "incomplete" && incomplete == "max_output_tokens":
		out.Finish = chat.FinishLength
	case raw.Status == "incomplete" && incomplete == "content_filter", refused:
		out.Finish = chat.FinishFiltered
	case raw.Status == "incomplete":
		out.Finish = chat.FinishOther
	case len(out.ToolCalls) > 0:
		out.Finish = chat.FinishToolCalls
	case raw.Status == "completed":
		out.Finish = chat.FinishStop
	default:
		out.Finish = chat.FinishOther
	}

	p := Parsed{Response: out, Output: raw.Output}
	for _, t := range raw.InputTransformations {
		if t.Action == "removed" && t.Type == "reasoning" {
			p.Dropped++
		}
	}
	return p, nil
}

// ApplyStrict undoes, on a parsed response, the nullable wrapping strict
// decoding needed (openaicompat.ApplyStrict's rule, for this dialect).
func ApplyStrict(req chat.Request, resp *chat.Response) {
	openaicompat.ApplyStrict(req, strictOpts, resp)
}

// SchemaMode says how a schema call went out: "json_schema", "json_object"
// or "".
func SchemaMode(req chat.Request) string { return openaicompat.SchemaMode(req, strictOpts) }
