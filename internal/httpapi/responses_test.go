package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// responsesBody is one OpenAI Responses request, the shape Codex sends to
// <base_url>/responses when its provider is configured with wire_api
// "responses".
const responsesBody = `{"model":"gpt-5","max_output_tokens":128,
 "instructions":"You are a reviewer.",
 "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`

// doResponses serves one Responses request through the real handler.
func (f *llmFixture) doResponses(w http.ResponseWriter, body string) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	f.server.Handler().ServeHTTP(w, req)
}

// TestResponsesAPITranslatesAndCharges proves the path Codex takes: it posts a
// Responses request with the session token, the control plane pins the
// session's model, forwards a chat-completions request upstream, and answers
// in the Responses shape while charging the same budget.
func TestResponsesAPITranslatesAndCharges(t *testing.T) {
	f := newLLMFixture(t, 1_000_000, 0)
	var forwarded map[string]any
	f.setUpstream(func(w http.ResponseWriter, _ *http.Request, body []byte) {
		_ = json.Unmarshal(body, &forwarded)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-m1","model":"stub","choices":[{"message":{"role":"assistant","content":"the answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":21,"completion_tokens":5}}`)
	})

	rec := httptest.NewRecorder()
	f.doResponses(rec, responsesBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}

	if got := forwarded["model"]; got != "stub" {
		t.Fatalf("upstream model = %v, want the session model", got)
	}
	encoded := mustMarshal(t, forwarded)
	if strings.Contains(string(encoded), "gpt-5") {
		t.Fatalf("harness model reached the upstream: %s", encoded)
	}

	var response struct {
		ID     string `json:"id"`
		Object string `json:"object"`
		Status string `json:"status"`
		Model  string `json:"model"`
		Output []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(response.ID, "resp_") || response.Object != "response" {
		t.Fatalf("response = %+v", response)
	}
	if response.Status != "completed" || response.Model != "stub" {
		t.Fatalf("response = %+v", response)
	}
	if len(response.Output) != 1 || response.Output[0].Type != "message" || response.Output[0].Content[0].Text != "the answer" {
		t.Fatalf("output = %+v", response.Output)
	}
	if response.Usage.InputTokens != 21 || response.Usage.OutputTokens != 5 || response.Usage.TotalTokens != 26 {
		t.Fatalf("usage = %+v", response.Usage)
	}

	usage := f.usage()
	if usage.PromptTokens != 21 || usage.CompletionTokens != 5 || usage.Requests != 1 {
		t.Fatalf("session usage = %+v", usage)
	}
}

// TestResponsesAPIRejectsUnknownToken keeps the route on the session token, not
// the admin token.
func TestResponsesAPIRejectsUnknownToken(t *testing.T) {
	f := newLLMFixture(t, 0, 0)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(responsesBody))
	req.Header.Set("Authorization", "Bearer not-a-session-token")
	rec := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if f.upstreamHits() != 0 {
		t.Fatalf("upstream hits = %d, want 0", f.upstreamHits())
	}
}

// TestResponsesAPIRefusesOverBudget checks the admit hook: a call after the
// session budget is spent answers an OpenAI error envelope and never reaches
// the provider. The first call spends the one-request budget.
func TestResponsesAPIRefusesOverBudget(t *testing.T) {
	f := newLLMFixture(t, 0, 1)
	f.setUpstream(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-b1","choices":[{"message":{"role":"assistant","content":"spend it"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1}}`)
	})
	first := httptest.NewRecorder()
	f.doResponses(first, responsesBody)
	if first.Code != http.StatusOK {
		t.Fatalf("first call status = %d body=%s", first.Code, first.Body.String())
	}
	rec := httptest.NewRecorder()
	f.doResponses(rec, responsesBody)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error.Message == "" || envelope.Error.Type != "rate_limit_error" {
		t.Fatalf("envelope = %+v", envelope)
	}
	if f.upstreamHits() != 1 {
		t.Fatalf("upstream hits = %d, want 1 for the admitted call only", f.upstreamHits())
	}
}

// TestResponsesAPIStreamsEvents covers a harness that asks for a stream: it
// gets the Responses event sequence, not the chat-completions one.
func TestResponsesAPIStreamsEvents(t *testing.T) {
	f := newLLMFixture(t, 1_000_000, 0)
	f.setUpstream(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-s1","choices":[{"message":{"role":"assistant","content":"streamed"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`)
	})
	body := strings.Replace(responsesBody, `"max_output_tokens":128`, `"max_output_tokens":128,"stream":true`, 1)
	rec := httptest.NewRecorder()
	f.doResponses(rec, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	for _, want := range []string{"event: response.created", `"delta":"streamed"`, "event: response.completed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "chat.completion") {
		t.Fatalf("stream carries the OpenAI chat shape:\n%s", out)
	}
	// A streamed call is charged from the same reported usage.
	if usage := f.usage(); usage.Requests != 1 || usage.PromptTokens != 7 {
		t.Fatalf("session usage = %+v", usage)
	}
}

// TestResponsesAPIModelsPinnedByUpstreamError covers an upstream rejection: the
// provider's message and status reach the harness in the Responses envelope,
// and the failed call is charged as forwarded.
func TestResponsesAPIModelsPinnedByUpstreamError(t *testing.T) {
	f := newLLMFixture(t, 1_000_000, 0)
	f.setUpstream(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"context too long","type":"invalid_request_error"}}`)
	})
	rec := httptest.NewRecorder()
	f.doResponses(rec, responsesBody)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error.Message != "context too long" {
		t.Fatalf("envelope = %+v", envelope)
	}
	if usage := f.usage(); usage.Requests != 1 {
		t.Fatalf("session usage = %+v, want the request recorded", usage)
	}
}

// TestResponsesAPIRejectsBadBody covers a body the translator cannot read: the
// request fails before any admission or upstream call.
func TestResponsesAPIRejectsBadBody(t *testing.T) {
	f := newLLMFixture(t, 0, 0)
	rec := httptest.NewRecorder()
	f.doResponses(rec, `{"input":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if f.upstreamHits() != 0 {
		t.Fatalf("upstream hits = %d, want 0", f.upstreamHits())
	}
}
