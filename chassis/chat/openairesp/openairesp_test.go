package openairesp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/chat"
)

var echoTool = chat.Tool{
	Name:        "lab_echo",
	Description: "Repeat a short text back.",
	Parameters:  json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"loud":{"type":"boolean"}},"required":["text"],"additionalProperties":false}`),
	Binding:     json.RawMessage(`{"capability":"lab.echo"}`),
}

func build(t *testing.T, req chat.Request, stored map[int]json.RawMessage) string {
	t.Helper()
	b, err := BuildBody(req, "gpt-6.2-sol", stored)
	if err != nil {
		t.Fatalf("BuildBody: %v", err)
	}
	return string(b)
}

// The bodies, byte for byte. The outer object is a map, so its keys are in
// alphabetical order; an item's keys are too.
func TestBuildBodyGolden(t *testing.T) {
	no := false
	cases := []struct {
		name string
		req  chat.Request
		want string
	}{
		{
			name: "a plain call: messages as they are, nothing kept at the provider",
			req: chat.Request{Messages: []chat.Message{
				{Role: "system", Content: "Be terse."},
				{Role: "user", Content: "hi", Name: "matt"},
			}},
			want: `{"include":["reasoning.encrypted_content"],"input":[{"content":"Be terse.","role":"system"},{"content":"hi","role":"user"}],"model":"gpt-6.2-sol","store":false}`,
		},
		{
			name: "tools: flat definitions, strict always written, no binding",
			req: chat.Request{
				Messages:   []chat.Message{{Role: "user", Content: "repeat hello"}},
				Tools:      []chat.Tool{echoTool},
				ToolChoice: chat.ToolChoiceAuto,
				Parallel:   &no,
			},
			want: `{"include":["reasoning.encrypted_content"],"input":[{"content":"repeat hello","role":"user"}],"model":"gpt-6.2-sol","parallel_tool_calls":false,"store":false,"tool_choice":"auto","tools":[{"description":"Repeat a short text back.","name":"lab_echo","parameters":{"type":"object","properties":{"text":{"type":"string"},"loud":{"type":"boolean"}},"required":["text"],"additionalProperties":false},"strict":false,"type":"function"}]}`,
		},
		{
			name: "reasoning and a cache key",
			req: chat.Request{
				Messages:  []chat.Message{{Role: "user", Content: "think"}},
				Reasoning: "low",
				CacheKey:  "run_1",
			},
			want: `{"include":["reasoning.encrypted_content"],"input":[{"content":"think","role":"user"}],"model":"gpt-6.2-sol","prompt_cache_key":"run_1","reasoning":{"effort":"low"},"store":false}`,
		},
		{
			name: "a transcript: words, a turn of calls as bare items, their results",
			req: chat.Request{
				Messages: []chat.Message{
					{Role: "user", Content: "repeat a and b"},
					{Role: "assistant", Content: "On it.", ToolCalls: []chat.ToolCall{
						{ID: "call_a", Name: "lab_echo", Arguments: json.RawMessage(`{"text":"a"}`)},
						{ID: "call_b", Name: "lab_echo", Raw: "not json"},
					}},
					{Role: "tool", ToolCallID: "call_a", Content: "a"},
					{Role: "tool", ToolCallID: "call_b", Content: "arguments were not JSON", IsError: true},
					{Role: "assistant", Content: ""},
					{Role: "assistant", Content: "Done."},
				},
				Tools: []chat.Tool{echoTool},
			},
			want: `{"include":["reasoning.encrypted_content"],"input":[{"content":"repeat a and b","role":"user"},{"content":"On it.","role":"assistant"},{"arguments":"{\"text\":\"a\"}","call_id":"call_a","name":"lab_echo","type":"function_call"},{"arguments":"not json","call_id":"call_b","name":"lab_echo","type":"function_call"},{"call_id":"call_a","output":"a","type":"function_call_output"},{"call_id":"call_b","output":"arguments were not JSON","type":"function_call_output"},{"content":"Done.","role":"assistant"}],"model":"gpt-6.2-sol","store":false,"tools":[{"description":"Repeat a short text back.","name":"lab_echo","parameters":{"type":"object","properties":{"text":{"type":"string"},"loud":{"type":"boolean"}},"required":["text"],"additionalProperties":false},"strict":false,"type":"function"}]}`,
		},
		{
			name: "one tool forced",
			req: chat.Request{
				Messages:   []chat.Message{{Role: "user", Content: "x"}},
				Tools:      []chat.Tool{{Name: "t", Parameters: json.RawMessage(`{"type":"object"}`)}},
				ToolChoice: "t",
			},
			want: `{"include":["reasoning.encrypted_content"],"input":[{"content":"x","role":"user"}],"model":"gpt-6.2-sol","store":false,"tool_choice":{"name":"t","type":"function"},"tools":[{"name":"t","parameters":{"type":"object"},"strict":false,"type":"function"}]}`,
		},
	}
	for _, c := range cases {
		if got := build(t, c.req, nil); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// A turn's stored raw items go in its place, verbatim and in order, with
// the bytes untouched (an encoder that escaped HTML would rewrite them).
// A turn with no stored items, and a stored value that is not an array of
// items, are translated from the message.
func TestBuildBodyStoredItems(t *testing.T) {
	stored := `[{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAA<&>=="},{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_a","name":"lab_echo","arguments":"{\"text\":\"a\"}"}]`
	req := chat.Request{
		Messages: []chat.Message{
			{Role: "user", Content: "repeat a"},
			{Role: "assistant", ToolCalls: []chat.ToolCall{{ID: "call_a", Name: "lab_echo", Arguments: json.RawMessage(`{"text":"a"}`)}}},
			{Role: "tool", ToolCallID: "call_a", Content: "a"},
		},
	}
	got := build(t, req, map[int]json.RawMessage{1: json.RawMessage(stored)})
	inner := strings.TrimSuffix(strings.TrimPrefix(stored, "["), "]")
	want := `"input":[{"content":"repeat a","role":"user"},` + inner + `,{"call_id":"call_a","output":"a","type":"function_call_output"}]`
	if !strings.Contains(got, want) {
		t.Errorf("stored items not spliced verbatim:\n got %s\nwant it to contain %s", got, want)
	}
	if strings.Contains(got, `"type":"function_call","call_id"`) && strings.Count(got, `"call_id":"call_a"`) != 2 {
		t.Errorf("the turn was sent twice: %s", got)
	}

	for name, bad := range map[string]json.RawMessage{"not an array": json.RawMessage(`{"x":1}`), "empty": json.RawMessage(`[]`), "garbage": json.RawMessage(`nope`)} {
		got := build(t, req, map[int]json.RawMessage{1: bad})
		if !strings.Contains(got, `{"arguments":"{\"text\":\"a\"}","call_id":"call_a","name":"lab_echo","type":"function_call"}`) {
			t.Errorf("%s: the turn was not translated from the message: %s", name, got)
		}
	}
	// An entry for a turn that has no calls is ignored.
	if got := build(t, req, map[int]json.RawMessage{0: json.RawMessage(stored)}); strings.Contains(got, "rs_1") {
		t.Errorf("stored items were put in place of a turn without calls: %s", got)
	}
}

// Strict decoding: a tool whose schema qualifies carries its strict schema
// and strict:true; one that does not stays strict:false. A schema answer is
// json_schema under strict decoding and JSON mode otherwise, under the rule
// the other dialect applies (a message must mention JSON).
func TestBuildBodyStrictAndSchema(t *testing.T) {
	var body map[string]any
	req := chat.Request{
		Messages: []chat.Message{{Role: "user", Content: "x"}},
		Tools: []chat.Tool{
			echoTool,
			{Name: "open", Parameters: json.RawMessage(`{"type":"object","properties":{"a":{}}}`)},
		},
		Strict: chat.StrictPrefer,
	}
	if err := json.Unmarshal([]byte(build(t, req, nil)), &body); err != nil {
		t.Fatal(err)
	}
	tools := body["tools"].([]any)
	first, second := tools[0].(map[string]any), tools[1].(map[string]any)
	if first["strict"] != true {
		t.Errorf("a qualifying tool under strict decoding: strict = %v", first["strict"])
	}
	if req := first["parameters"].(map[string]any)["required"].([]any); len(req) != 2 {
		t.Errorf("the strict schema requires every field: %v", req)
	}
	if second["strict"] != false {
		t.Errorf("a tool that does not qualify: strict = %v", second["strict"])
	}

	schema := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)
	strict := build(t, chat.Request{Messages: []chat.Message{{Role: "user", Content: "x"}}, Schema: schema, Strict: chat.StrictPrefer}, nil)
	if !strings.Contains(strict, `"text":{"format":{"name":"answer","schema":`) || !strings.Contains(strict, `"strict":true,"type":"json_schema"}}`) {
		t.Errorf("strict schema: %s", strict)
	}
	mode := build(t, chat.Request{Messages: []chat.Message{{Role: "user", Content: "Answer in JSON."}}, Schema: schema}, nil)
	if !strings.Contains(mode, `"text":{"format":{"type":"json_object"}}`) {
		t.Errorf("JSON mode: %s", mode)
	}
	plain := build(t, chat.Request{Messages: []chat.Message{{Role: "user", Content: "no such word here"}}, Schema: schema}, nil)
	if strings.Contains(plain, `"text"`) {
		t.Errorf("a schema call that does not mention JSON asked for a format: %s", plain)
	}
	if got := SchemaMode(chat.Request{Messages: []chat.Message{{Role: "user", Content: "x"}}, Schema: schema, Strict: chat.StrictPrefer}); got != "json_schema" {
		t.Errorf("SchemaMode = %q", got)
	}
}

func TestParseResponse(t *testing.T) {
	body := `{"id":"resp_1","model":"gpt-6.2-sol-2026-11-17","status":"completed",
	 "output":[
	  {"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAAblob"},
	  {"id":"msg_1","type":"message","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"On "},{"type":"output_text","text":"it."}]},
	  {"id":"fc_1","type":"function_call","status":"completed","call_id":"call_a","name":"lab_echo","arguments":"{\"text\":\"a\"}"},
	  {"id":"fc_2","type":"function_call","status":"completed","call_id":"call_b","name":"lab_echo","arguments":"oops"},
	  {"id":"fc_3","type":"function_call","status":"completed","call_id":"call_c","name":"noargs","arguments":""}
	 ],
	 "usage":{"input_tokens":120,"output_tokens":40,"input_tokens_details":{"cached_tokens":64},"output_tokens_details":{"reasoning_tokens":16}},
	 "input_transformations":[{"action":"removed","id":"rs_0","reason":"prefix_mismatch","type":"reasoning"},{"action":"removed","id":"x","reason":"y","type":"other"}]}`
	p, err := ParseResponse([]byte(body), "openai", "gpt-6.2-sol", 321, 1)
	if err != nil {
		t.Fatalf("ParseResponse: %v", err)
	}
	r := p.Response
	if r.Text != "On it." || r.Finish != chat.FinishToolCalls || r.ResponseID != "resp_1" || r.Model != "gpt-6.2-sol-2026-11-17" {
		t.Errorf("text %q finish %q id %q model %q", r.Text, r.Finish, r.ResponseID, r.Model)
	}
	if r.TokensIn != 120 || r.TokensOut != 40 || r.TokensCached != 64 || r.TokensReasoning != 16 || r.LatencyMS != 321 || r.Retries != 1 || r.Provider != "openai" {
		t.Errorf("usage and facts: %+v", r)
	}
	if len(r.ToolCalls) != 3 {
		t.Fatalf("calls = %d", len(r.ToolCalls))
	}
	if c := r.ToolCalls[0]; c.ID != "call_a" || c.Name != "lab_echo" || string(c.Arguments) != `{"text":"a"}` || c.Raw != "" {
		t.Errorf("the call's id is the call_id, never the item id: %+v", c)
	}
	if c := r.ToolCalls[1]; c.Arguments != nil || c.Raw != "oops" {
		t.Errorf("arguments that are not JSON are kept raw: %+v", c)
	}
	if c := r.ToolCalls[2]; string(c.Arguments) != `{}` {
		t.Errorf("no arguments is {}: %+v", c)
	}
	if p.Dropped != 1 {
		t.Errorf("Dropped = %d, want the one removed reasoning item", p.Dropped)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(p.Output, &items); err != nil || len(items) != 5 || !strings.Contains(string(items[0]), `"encrypted_content":"gAAAblob"`) {
		t.Errorf("Output is not the raw output array: %s (%v)", p.Output, err)
	}
	if b, _ := json.Marshal(r); strings.Contains(string(b), "gAAAblob") {
		t.Errorf("the blob reached the neutral Response: %s", b)
	}
}

func TestParseResponseFinishAndErrors(t *testing.T) {
	cases := []struct {
		name, body, finish string
	}{
		{"words alone", `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`, chat.FinishStop},
		{"cut short, with a call", `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","call_id":"c","name":"t","arguments":"{\"a\":"}]}`, chat.FinishLength},
		{"cut short before any output", `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}`, chat.FinishLength},
		{"filtered", `{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}`, chat.FinishFiltered},
		{"a refusal", `{"status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"I can't help with that."}]}]}`, chat.FinishFiltered},
		{"another reason", `{"status":"incomplete","incomplete_details":{"reason":"reasoning_deadline_exceeded"},"output":[]}`, chat.FinishOther},
		{"a status this code does not know", `{"status":"queued","output":[]}`, chat.FinishOther},
	}
	for _, c := range cases {
		p, err := ParseResponse([]byte(c.body), "openai", "m", 0, 0)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if p.Response.Finish != c.finish {
			t.Errorf("%s: finish = %q, want %q", c.name, p.Response.Finish, c.finish)
		}
	}
	if p, _ := ParseResponse([]byte(cases[4].body), "openai", "m", 0, 0); p.Response.Text != "I can't help with that." {
		t.Errorf("a refusal's words are the text: %q", p.Response.Text)
	}

	for name, body := range map[string]string{
		"empty":     ``,
		"malformed": `{"status":`,
		"failed":    `{"status":"failed","error":{"code":"server_error","message":"The model produced invalid output."},"output":[]}`,
		"nothing":   `{}`,
	} {
		_, err := ParseResponse([]byte(body), "openai", "m", 0, 0)
		pe, ok := err.(*chat.ProviderParseError)
		if !ok {
			t.Errorf("%s: err = %v, want a ProviderParseError", name, err)
			continue
		}
		if name == "failed" && !strings.Contains(pe.Reason, "invalid output") {
			t.Errorf("failed: the provider's message is the reason: %q", pe.Reason)
		}
	}
}

// Strict decoding wraps an optional field as nullable; the null the model
// returns for it is removed, so the executor sees the field absent.
func TestApplyStrict(t *testing.T) {
	req := chat.Request{Tools: []chat.Tool{echoTool}, Strict: chat.StrictPrefer}
	resp := chat.Response{ToolCalls: []chat.ToolCall{{ID: "c", Name: "lab_echo", Arguments: json.RawMessage(`{"text":"a","loud":null}`)}}}
	ApplyStrict(req, &resp)
	if got := string(resp.ToolCalls[0].Arguments); got != `{"text":"a"}` {
		t.Errorf("arguments = %s", got)
	}
}
