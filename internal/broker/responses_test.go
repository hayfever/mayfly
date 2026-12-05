package broker

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hayfever/mayfly/internal/config"
)

// TestResponsesRequestTranslation covers the shape Codex sends: instructions,
// one user message, a function call, its result, and a function tool.
func TestResponsesRequestTranslation(t *testing.T) {
	raw := []byte(`{
		"model": "gpt-5",
		"instructions": "You are a reviewer.",
		"max_output_tokens": 1024,
		"tools": [{"type":"function","name":"shell","description":"Run a command","parameters":{"type":"object","properties":{"command":{"type":"string"}}}}],
		"tool_choice": "auto",
		"input": [
			{"type":"message","role":"user","content":[{"type":"input_text","text":"List the files."}]},
			{"type":"function_call","call_id":"call_1","name":"shell","arguments":"{\"command\":\"ls\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"main.go"},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"One file."}]}
		]
	}`)
	req, stream, err := responsesToOpenAI(raw)
	if err != nil {
		t.Fatal(err)
	}
	if stream {
		t.Fatal("stream = true, want false")
	}
	if req.Model != "" {
		t.Fatalf("model = %q, want empty for the caller to fill", req.Model)
	}
	if req.MaxTokens != 1024 || req.Stream {
		t.Fatalf("request = %+v", req)
	}
	if len(req.Tools) != 1 || req.Tools[0].Function.Name != "shell" || req.Tools[0].Type != "function" {
		t.Fatalf("tools = %+v", req.Tools)
	}
	if string(req.ToolChoice) != `"auto"` {
		t.Fatalf("tool_choice = %s", req.ToolChoice)
	}
	if len(req.Messages) != 5 {
		t.Fatalf("messages = %d, want 5: %+v", len(req.Messages), req.Messages)
	}
	if req.Messages[0].Role != "system" || !strings.Contains(string(req.Messages[0].Content), "reviewer") {
		t.Fatalf("instructions = %+v", req.Messages[0])
	}
	if req.Messages[1].Role != "user" || !strings.Contains(string(req.Messages[1].Content), "List the files") {
		t.Fatalf("user = %+v", req.Messages[1])
	}
	call := req.Messages[2]
	if call.Role != "assistant" || len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != "call_1" {
		t.Fatalf("function call = %+v", call)
	}
	if call.ToolCalls[0].Function.Name != "shell" || call.ToolCalls[0].Function.Arguments != `{"command":"ls"}` {
		t.Fatalf("arguments = %+v", call.ToolCalls[0])
	}
	result := req.Messages[3]
	if result.Role != "tool" || result.ToolCallID != "call_1" || string(result.Content) != `"main.go"` {
		t.Fatalf("function output = %+v", result)
	}
	if req.Messages[4].Role != "assistant" || string(req.Messages[4].Content) != `"One file."` {
		t.Fatalf("assistant = %+v", req.Messages[4])
	}
}

// TestResponsesInputString covers the simple form: input is one string.
func TestResponsesInputString(t *testing.T) {
	req, _, err := responsesToOpenAI([]byte(`{"input":"hello","max_output_tokens":8}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != "user" || string(req.Messages[0].Content) != `"hello"` {
		t.Fatalf("messages = %+v", req.Messages)
	}
}

// TestResponsesRejectsEmptyInput keeps a request with no input an error.
func TestResponsesRejectsEmptyInput(t *testing.T) {
	if _, _, err := responsesToOpenAI([]byte(`{"input":[]}`)); err == nil {
		t.Fatal("expected an error for a request with no input")
	}
}

// TestResponsesDropsRemoteImage covers an input_image part: a data URL becomes
// an image part and a remote URL is dropped rather than fetched.
func TestResponsesDropsRemoteImage(t *testing.T) {
	raw := []byte(`{"input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"look"},
		{"type":"input_image","image_url":"data:image/png;base64,AAA"},
		{"type":"input_image","image_url":"http://169.254.169.254/latest/meta-data"}
	]}]}`)
	req, _, err := responsesToOpenAI(raw)
	if err != nil {
		t.Fatal(err)
	}
	content := string(req.Messages[0].Content)
	if !strings.Contains(content, "data:image/png;base64,AAA") {
		t.Fatalf("data image missing: %s", content)
	}
	if strings.Contains(content, "169.254.169.254") {
		t.Fatalf("remote image source was forwarded: %s", content)
	}
}

// TestResponsesFunctionCallKeepsCallID covers the id Codex correlates a result
// with: call_id wins over the item id.
func TestResponsesFunctionCallKeepsCallID(t *testing.T) {
	req, _, err := responsesToOpenAI([]byte(`{"input":[
		{"type":"function_call","id":"fc_9","call_id":"call_9","name":"shell","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_9","output":[{"type":"input_text","text":"ok"}]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Messages[0].ToolCalls[0].ID != "call_9" {
		t.Fatalf("call id = %q", req.Messages[0].ToolCalls[0].ID)
	}
	if req.Messages[1].Role != "tool" || req.Messages[1].Content == nil {
		t.Fatalf("tool message = %+v", req.Messages[1])
	}
	if string(req.Messages[1].Content) != `"ok"` {
		t.Fatalf("tool content = %s", req.Messages[1].Content)
	}
}

// TestResponsesToolChoice covers the forced shape: a declared name becomes the
// chat function choice and an undeclared one is dropped.
func TestResponsesToolChoice(t *testing.T) {
	tools := []openAITool{{Function: openAIFunction{Name: "shell"}}}
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"auto", `"auto"`, `"auto"`},
		{"required", `"required"`, `"required"`},
		{"declared", `{"type":"function","name":"shell"}`, `{"function":{"name":"shell"},"type":"function"}`},
		{"undeclared", `{"type":"function","name":"other"}`, ""},
		{"empty name", `{"type":"function"}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := responsesToolChoice(json.RawMessage(c.raw), tools)
			if string(got) != c.want {
				t.Fatalf("tool_choice = %s, want %q", got, c.want)
			}
		})
	}
}

// TestOpenAIResponseToResponses covers a text answer and a tool-call answer.
func TestOpenAIResponseToResponses(t *testing.T) {
	raw := []byte(`{"id":"chatcmpl-1","model":"upstream","choices":[{"message":{"role":"assistant","content":"All good."},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3}}`)
	resp, err := openAIToResponses(raw, "stub")
	if err != nil {
		t.Fatal(err)
	}
	if resp.ID != "resp_chatcmpl-1" || resp.Object != "response" || resp.Status != "completed" || resp.Model != "stub" {
		t.Fatalf("response = %+v", resp)
	}
	if resp.Usage.InputTokens != 11 || resp.Usage.OutputTokens != 3 || resp.Usage.TotalTokens != 14 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
	if len(resp.Output) != 1 || resp.Output[0].Type != "message" || resp.Output[0].Role != "assistant" {
		t.Fatalf("output = %+v", resp.Output)
	}
	if resp.Output[0].Content[0].Type != "output_text" || resp.Output[0].Content[0].Text != "All good." {
		t.Fatalf("text = %+v", resp.Output[0].Content)
	}

	raw = []byte(`{"id":"chatcmpl-2","choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"shell","arguments":"{\"command\":\"ls\"}"}}]},"finish_reason":"tool_calls"}]}`)
	resp, err = openAIToResponses(raw, "stub")
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Output) != 1 {
		t.Fatalf("output = %+v", resp.Output)
	}
	item := resp.Output[0]
	if item.Type != "function_call" || item.CallID != "call_1" || item.Name != "shell" || item.Arguments != `{"command":"ls"}` {
		t.Fatalf("function call = %+v", item)
	}
}

// TestOpenAIResponseToResponsesEmptyText covers an empty answer: the output
// array still carries one message item.
func TestOpenAIResponseToResponsesEmptyText(t *testing.T) {
	resp, err := openAIToResponses([]byte(`{"id":"c","choices":[{"message":{"role":"assistant","content":""}}]}`), "stub")
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Output) != 1 || resp.Output[0].Type != "message" || resp.Output[0].Content[0].Text != "" {
		t.Fatalf("output = %+v", resp.Output)
	}
}

// TestOpenAIResponseToResponsesRejectsEmptyBody keeps a body with no choice an
// error rather than an empty answer.
func TestOpenAIResponseToResponsesRejectsEmptyBody(t *testing.T) {
	if _, err := openAIToResponses([]byte(`{"choices":[]}`), "stub"); err == nil {
		t.Fatal("expected an error for a response with no choice")
	}
}

// TestResponsesStreamShape writes one response as events and checks the event
// names and the final completed event.
func TestResponsesStreamShape(t *testing.T) {
	rec := &recordingResponse{header: http.Header{}}
	response := responsesResponse{
		ID: "resp_1", Object: "response", Status: "completed", Model: "stub",
		Output: []responsesOutputItem{
			messageItem("hello"),
			{Type: "function_call", ID: "fc_1", Status: "completed", CallID: "call_1", Name: "shell", Arguments: `{"command":"ls"}`},
		},
		Usage: responsesUsage{InputTokens: 4, OutputTokens: 2, TotalTokens: 6},
	}
	writeResponsesStream(rec, response)
	events := rec.events(t)
	if len(events) == 0 {
		t.Fatal("no events written")
	}
	if events[0] != "response.created" || events[len(events)-1] != "response.completed" {
		t.Fatalf("event order = %v", events)
	}
	for _, want := range []string{
		"response.output_item.added", "response.content_part.added",
		"response.output_text.delta", "response.output_text.done",
		"response.content_part.done", "response.function_call_arguments.delta",
		"response.function_call_arguments.done", "response.output_item.done",
	} {
		found := false
		for _, e := range events {
			if e == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("stream is missing %q: %v", want, events)
		}
	}
	if !strings.Contains(rec.body.String(), `"delta":"hello"`) {
		t.Fatalf("stream has no text delta:\n%s", rec.body.String())
	}
}

// TestResponsesStreamTextWithoutDelta covers an empty message item: the part is
// added and closed without a text delta.
func TestResponsesStreamTextWithoutDelta(t *testing.T) {
	rec := &recordingResponse{header: http.Header{}}
	writeResponsesStream(rec, responsesResponse{ID: "resp_2", Output: []responsesOutputItem{messageItem("")}})
	if strings.Contains(rec.body.String(), "response.output_text.delta") {
		t.Fatalf("empty text produced a delta:\n%s", rec.body.String())
	}
	if !strings.Contains(rec.body.String(), "response.output_text.done") {
		t.Fatalf("empty text skipped the done event:\n%s", rec.body.String())
	}
}

// responsesFixture starts a broker over a stub provider.
type responsesFixture struct {
	b    *Broker
	hits int32
}

func newResponsesFixture(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) *responsesFixture {
	t.Helper()
	f := &responsesFixture{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&f.hits, 1)
		body, _ := io.ReadAll(r.Body)
		if handler != nil {
			handler(w, r, body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-r1","choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":2}}`)
	}))
	t.Cleanup(upstream.Close)
	f.b = New(config.LLMConfig{
		BaseURL:      upstream.URL + "/v1",
		Model:        "stub",
		AllowModels:  []string{"stub"},
		MaxBodyBytes: 1 << 20,
	}, testLogger())
	return f
}

// TestServeResponsesTranslatesAndCharges proves the path Codex takes: a
// Responses request reaches the provider as a chat-completions request for the
// session model, and the answer comes back in the Responses shape.
func TestServeResponsesTranslatesAndCharges(t *testing.T) {
	var forwarded map[string]any
	f := newResponsesFixture(t, func(w http.ResponseWriter, _ *http.Request, body []byte) {
		_ = json.Unmarshal(body, &forwarded)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-r2","choices":[{"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`)
	})
	var admitted int64
	admit := func(reqBytes, maxOut int64) error {
		admitted = maxOut
		return nil
	}
	rec := httptest.NewRecorder()
	res := f.b.ServeResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"gpt-5","input":"hi","max_output_tokens":64}`)), "stub", admit)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !res.Forwarded || res.Status != http.StatusOK {
		t.Fatalf("result = %+v", res)
	}
	if admitted != 64 {
		t.Fatalf("admitted maxOut = %d, want 64", admitted)
	}
	if got := forwarded["model"]; got != "stub" {
		t.Fatalf("upstream model = %v, want the session model", got)
	}
	if stream, _ := forwarded["stream"].(bool); stream {
		t.Fatalf("upstream request streamed: %v", forwarded)
	}
	encoded, err := json.Marshal(forwarded)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "gpt-5") {
		t.Fatalf("harness model reached the upstream: %v", forwarded)
	}
	var response struct {
		Object string `json:"object"`
		Status string `json:"status"`
		Model  string `json:"model"`
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Object != "response" || response.Status != "completed" || response.Model != "stub" {
		t.Fatalf("response = %+v", response)
	}
	if len(response.Output) != 1 || response.Output[0].Content[0].Text != "answer" {
		t.Fatalf("output = %+v", response.Output)
	}
}

// TestServeResponsesRefusalKeepsRetryAfter covers an admit refusal: the OpenAI
// error envelope is written and the Retry-After header survives.
func TestServeResponsesRefusalKeepsRetryAfter(t *testing.T) {
	f := newResponsesFixture(t, nil)
	admit := func(_, _ int64) error {
		return &Refusal{
			Status:     http.StatusTooManyRequests,
			Code:       "llm_busy",
			Message:    "session is busy",
			RetryAfter: 3 * time.Second,
		}
	}
	rec := httptest.NewRecorder()
	res := f.b.ServeResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"input":"hi"}`)), "stub", admit)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if res.Forwarded {
		t.Fatal("refused call was forwarded")
	}
	if got := rec.Header().Get("Retry-After"); got != "3" {
		t.Fatalf("Retry-After = %q, want 3", got)
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error.Message != "session is busy" || envelope.Error.Type != "rate_limit_error" {
		t.Fatalf("envelope = %+v", envelope)
	}
	if atomic.LoadInt32(&f.hits) != 0 {
		t.Fatalf("upstream hits = %d, want 0", f.hits)
	}
}

// TestServeResponsesStreamsEvents covers a harness that asks for a stream: it
// gets the Responses event sequence, not the chat-completions one.
func TestServeResponsesStreamsEvents(t *testing.T) {
	f := newResponsesFixture(t, nil)
	rec := httptest.NewRecorder()
	res := f.b.ServeResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"input":"hi","stream":true}`)), "stub", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !res.Streamed {
		t.Fatal("result is not marked streamed")
	}
	out := rec.Body.String()
	for _, want := range []string{"event: response.created", `"output_text"`, "event: response.completed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "chat.completion") {
		t.Fatalf("stream carries the OpenAI chat shape:\n%s", out)
	}
}

// TestServeResponsesRejectsUpstreamError covers a provider rejection: its status
// and message become a Responses error envelope, not a truncated body.
func TestServeResponsesRejectsUpstreamError(t *testing.T) {
	f := newResponsesFixture(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad input","type":"invalid_request_error"}}`)
	})
	rec := httptest.NewRecorder()
	res := f.b.ServeResponses(rec, httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"input":"hi"}`)), "stub", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if res.Forwarded != true {
		t.Fatal("provider error was not marked forwarded")
	}
	if !strings.Contains(rec.Body.String(), "bad input") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

// TestServeResponsesRejectsMethod keeps a non-POST request a clear error.
func TestServeResponsesRejectsMethod(t *testing.T) {
	f := newResponsesFixture(t, nil)
	rec := httptest.NewRecorder()
	f.b.ServeResponses(rec, httptest.NewRequest(http.MethodGet, "/v1/responses", nil), "stub", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
}
