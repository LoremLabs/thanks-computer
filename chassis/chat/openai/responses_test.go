package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/chat"
	"github.com/loremlabs/thanks-computer/chassis/secrets"
)

// scriptTransport answers each request with the next scripted reply and
// keeps what was asked: the URL and the body.
type scriptTransport struct {
	replies []scriptReply
	urls    []string
	bodies  []string
}

type scriptReply struct {
	status int
	body   string
}

func (t *scriptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(req.Body)
	t.urls = append(t.urls, req.URL.String())
	t.bodies = append(t.bodies, string(b))
	r := scriptReply{status: 200, body: `{"status":"completed","output":[]}`}
	if n := len(t.urls) - 1; n < len(t.replies) {
		r = t.replies[n]
	}
	return &http.Response{StatusCode: r.status, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req}, nil
}

func testBag() *secrets.SecretBag {
	bag := &secrets.SecretBag{}
	bag.Set("OPENAI_KEY", []byte("sk-test"))
	return bag
}

var echoTool = chat.Tool{Name: "lab_echo", Description: "Repeat a short text back.",
	Parameters: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`)}

// WITH api = "responses" goes to /v1/responses in that endpoint's shape and
// its answer is read as the neutral Response. A request that names no api
// goes where it always went, in the body it always had.
func TestResponsesEndpointAndShape(t *testing.T) {
	rt := &scriptTransport{replies: []scriptReply{{200, `{"id":"resp_1","model":"gpt-6.2-sol","status":"completed",
	  "output":[{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAAblob"},
	            {"id":"fc_1","type":"function_call","status":"completed","call_id":"call_a","name":"lab_echo","arguments":"{\"text\":\"hello\"}"}],
	  "usage":{"input_tokens":90,"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12}}}`}}}
	b, err := chat.Open("openai", chat.Config{HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	ac, ok := b.(chat.APICapable)
	if !ok || !ac.SupportsAPI(chat.APIResponses) || ac.SupportsAPI("batch") {
		t.Fatalf("openai backend must speak the responses api and no other")
	}
	req := chat.Request{
		Model:     "gpt-6.2-sol",
		Messages:  []chat.Message{{Role: "user", Content: "repeat hello"}},
		Tools:     []chat.Tool{echoTool},
		Reasoning: "low",
		API:       chat.APIResponses,
	}
	resp, err := b.Run(context.Background(), req, testBag())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rt.urls[0] != "https://api.openai.com/v1/responses" {
		t.Errorf("url = %s", rt.urls[0])
	}
	want := `{"include":["reasoning.encrypted_content"],"input":[{"content":"repeat hello","role":"user"}],"model":"gpt-6.2-sol","reasoning":{"effort":"low"},"store":false,"tools":[{"description":"Repeat a short text back.","name":"lab_echo","parameters":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false},"strict":false,"type":"function"}]}`
	if rt.bodies[0] != want {
		t.Errorf("body:\n got %s\nwant %s", rt.bodies[0], want)
	}
	if resp.Finish != chat.FinishToolCalls || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_a" || resp.TokensReasoning != 12 || resp.ResponseID != "resp_1" {
		t.Errorf("answer: %+v", resp)
	}
	if out, _ := json.Marshal(resp); strings.Contains(string(out), "gAAAblob") {
		t.Errorf("the encrypted reasoning reached the Response: %s", out)
	}

	// No api: the old endpoint and the old body.
	rt2 := &captureURL{}
	b2, _ := chat.Open("openai", chat.Config{HTTPClient: &http.Client{Transport: rt2}})
	plain := req
	plain.API = ""
	if _, err := b2.Run(context.Background(), plain, testBag()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rt2.url != "https://api.openai.com/v1/chat/completions" {
		t.Errorf("a request with no api went to %s", rt2.url)
	}
	if !strings.Contains(rt2.body, `"reasoning_effort":"low"`) || strings.Contains(rt2.body, `"store"`) {
		t.Errorf("a request with no api is not the Chat Completions body: %s", rt2.body)
	}
}

type captureURL struct{ url, body string }

func (t *captureURL) RoundTrip(req *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(req.Body)
	t.url, t.body = req.URL.String(), string(b)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok"}}]}`)), Request: req}, nil
}

// The provider's refusal comes back with its status and its words; a 401's
// body is never kept.
func TestResponsesErrors(t *testing.T) {
	rt := &scriptTransport{replies: []scriptReply{
		{400, `{"error":{"message":"Unsupported value: 'reasoning.effort' does not support 'none' with this model.","type":"invalid_request_error","param":"reasoning.effort","code":"unsupported_value"}}`},
		{401, `{"error":{"message":"Incorrect API key provided: sk-test"}}`},
	}}
	b, _ := chat.Open("openai", chat.Config{HTTPClient: &http.Client{Transport: rt}})
	req := chat.Request{Model: "gpt-6.2-sol", Messages: []chat.Message{{Role: "user", Content: "x"}}, API: chat.APIResponses}
	_, err := b.Run(context.Background(), req, testBag())
	he, ok := err.(*chat.ProviderHTTPError)
	if !ok || he.StatusCode != 400 || !strings.Contains(he.Body, "does not support 'none'") {
		t.Errorf("a 400: %v", err)
	}
	if _, err := b.Run(context.Background(), req, testBag()); err != chat.ErrAuthFailed {
		t.Errorf("a 401: %v", err)
	}
}

// TestLiveResponses asks the real endpoint. It runs only with OPENAI_KEY set
// and TXCO_LIVE_RESPONSES=1, so a stray key never makes the default run
// billable. It prints sizes and yes or no: never the key, never a blob.
//
//	OPENAI_KEY=… TXCO_LIVE_RESPONSES=1 go test -tags sqlite_fts5 ./chassis/chat/openai/ -run TestLiveResponses -v
//
// For each model: a first turn that offers a tool at the default reasoning
// (the thing Chat Completions refuses), then the transcript resent with the
// tool's result, as the pony loop resends it.
func TestLiveResponses(t *testing.T) {
	key := os.Getenv("OPENAI_KEY")
	if key == "" || os.Getenv("TXCO_LIVE_RESPONSES") != "1" {
		t.Skip("set OPENAI_KEY and TXCO_LIVE_RESPONSES=1 to call the real endpoint")
	}
	b, err := chat.Open("openai", chat.Config{HTTPClient: &http.Client{Timeout: 2 * time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"gpt-6-luna", "gpt-6.2-sol"} {
		bag := &secrets.SecretBag{}
		bag.Set("OPENAI_KEY", []byte(key))
		msgs := []chat.Message{
			{Role: "system", Content: "You are terse. Work out the answer yourself, then use the tool to repeat it."},
			{Role: "user", Content: "A train leaves at 09:47 and arrives at 14:12 after two stops of 11 and 17 minutes. How many minutes was it moving? Call the tool to repeat just the number, then tell me the number."},
		}
		req := chat.Request{Model: model, Messages: msgs, Tools: []chat.Tool{echoTool}, API: chat.APIResponses}
		first, err := b.Run(context.Background(), req, bag)
		if err != nil {
			t.Errorf("%s: first turn: %v", model, err)
			continue
		}
		t.Logf("%s first turn: finish=%s calls=%d reasoning_tokens=%d", model, first.Finish, len(first.ToolCalls), first.TokensReasoning)
		if first.Finish != chat.FinishToolCalls || len(first.ToolCalls) == 0 {
			t.Errorf("%s: the model did not call the tool (finish %q)", model, first.Finish)
			continue
		}
		msgs = append(msgs, chat.Message{Role: "assistant", Content: first.Text, ToolCalls: first.ToolCalls})
		for _, c := range first.ToolCalls {
			msgs = append(msgs, chat.Message{Role: "tool", ToolCallID: c.ID, Content: "237"})
		}
		req.Messages = msgs
		second, err := b.Run(context.Background(), req, bag)
		if err != nil {
			t.Errorf("%s: the replayed turn: %v", model, err)
			continue
		}
		t.Logf("%s second turn: finish=%s text_chars=%d reasoning_tokens=%d", model, second.Finish, len(second.Text), second.TokensReasoning)
		if second.Finish != chat.FinishStop || !strings.Contains(second.Text, "237") {
			t.Errorf("%s: the answer after the tool's result: finish %q, 237 in text: %v", model, second.Finish, strings.Contains(second.Text, "237"))
		}
	}
}
