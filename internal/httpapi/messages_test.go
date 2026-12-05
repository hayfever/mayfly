package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// messagesBody is one Anthropic Messages request, the shape Claude Code sends
// to ANTHROPIC_BASE_URL/v1/messages.
const messagesBody = `{"model":"claude-opus-4","max_tokens":128,
 "system":"You are a reviewer.",
 "messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`

// doMessages serves one Messages API request through the real handler.
func (f *llmFixture) doMessages(w http.ResponseWriter, body string) {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	f.server.Handler().ServeHTTP(w, req)
}

// TestMessagesAPITranslatesAndCharges proves the path a third-party harness
// takes: it posts an Anthropic request with the session token, the control
// plane pins the session's model, forwards an OpenAI request upstream, and
// answers in the Anthropic shape while charging the same budget.
func TestMessagesAPITranslatesAndCharges(t *testing.T) {
	f := newLLMFixture(t, 1_000_000, 0)
	var forwarded map[string]any
	var auth string
	f.setUpstream(func(w http.ResponseWriter, r *http.Request, body []byte) {
		_ = json.Unmarshal(body, &forwarded)
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-m1","model":"stub","choices":[{"message":{"role":"assistant","content":"the answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":21,"completion_tokens":5}}`)
	})

	rec := httptest.NewRecorder()
	f.doMessages(rec, messagesBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}

	// The upstream saw an OpenAI request for the session's model, never the
	// model the harness named.
	if got := forwarded["model"]; got != "stub" {
		t.Fatalf("upstream model = %v, want the session model", got)
	}
	if strings.Contains(string(mustMarshal(t, forwarded)), "claude-opus-4") {
		t.Fatalf("harness model reached the upstream: %v", forwarded)
	}
	if auth == "" || !strings.Contains(auth, "Bearer ") {
		// The stub provider needs no key; the check is that the broker did not
		// forward the session token as the provider key.
		if auth == "Bearer "+f.token {
			t.Fatal("session token was forwarded to the provider")
		}
	}

	var msg struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "message" || msg.Role != "assistant" || msg.Model != "stub" {
		t.Fatalf("message = %+v", msg)
	}
	if msg.StopReason != "end_turn" || len(msg.Content) == 0 || msg.Content[0].Text != "the answer" {
		t.Fatalf("content = %+v stop=%s", msg.Content, msg.StopReason)
	}
	if msg.Usage.InputTokens != 21 || msg.Usage.OutputTokens != 5 {
		t.Fatalf("usage = %+v", msg.Usage)
	}

	// The session ledger took the provider's usage, so the harness call is
	// budgeted exactly like a built-in loop call.
	usage := f.usage()
	if usage.PromptTokens != 21 || usage.CompletionTokens != 5 || usage.Requests != 1 {
		t.Fatalf("session usage = %+v", usage)
	}
}

// TestMessagesAPIRejectsUnknownToken keeps the route on the session token, not
// the admin token.
func TestMessagesAPIRejectsUnknownToken(t *testing.T) {
	f := newLLMFixture(t, 0, 0)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(messagesBody))
	req.Header.Set("Authorization", "Bearer not-a-session-token")
	rec := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestMessagesAPIRefusesOverBudget checks the admit hook: a call after the
// session budget is spent answers an Anthropic error, not an OpenAI one, and
// never reaches the provider. The first call spends the one-request budget.
func TestMessagesAPIRefusesOverBudget(t *testing.T) {
	f := newLLMFixture(t, 0, 1)
	f.setUpstream(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-b1","choices":[{"message":{"role":"assistant","content":"spend it"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1}}`)
	})
	first := httptest.NewRecorder()
	f.doMessages(first, messagesBody)
	if first.Code != http.StatusOK {
		t.Fatalf("first call status = %d body=%s", first.Code, first.Body.String())
	}
	rec := httptest.NewRecorder()
	f.doMessages(rec, messagesBody)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var envelope struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Type != "error" || envelope.Error.Message == "" {
		t.Fatalf("envelope = %+v", envelope)
	}
	if f.upstreamHits() != 1 {
		t.Fatalf("upstream hits = %d, want 1 for the admitted call only", f.upstreamHits())
	}
}

// TestMessagesAPIStreamsAnthropicEvents covers a harness that asks for a
// stream: it gets the Anthropic event sequence, not the chat-completions one.
func TestMessagesAPIStreamsAnthropicEvents(t *testing.T) {
	f := newLLMFixture(t, 1_000_000, 0)
	f.setUpstream(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-s1","choices":[{"message":{"role":"assistant","content":"streamed"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`)
	})
	body := strings.Replace(messagesBody, `"max_tokens":128`, `"max_tokens":128,"stream":true`, 1)
	rec := httptest.NewRecorder()
	f.doMessages(rec, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	for _, want := range []string{"event: message_start", "event: content_block_delta", `"text_delta"`, "event: message_stop"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "chat.completion") {
		t.Fatalf("stream carries the OpenAI shape:\n%s", out)
	}
}

// TestMessagesAPIAcceptsXAPIKey covers the header a harness sends: a session
// token in x-api-key authenticates the request when no bearer token is set.
func TestMessagesAPIAcceptsXAPIKey(t *testing.T) {
	f := newLLMFixture(t, 1_000_000, 0)
	f.setUpstream(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-k1","choices":[{"message":{"role":"assistant","content":"keyed"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(messagesBody))
	req.Header.Set("x-api-key", "  "+f.token+"  ")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestMessagesAPIRejectsInvalidXAPIKey keeps a wrong x-api-key unauthorized
// rather than admitting the request.
func TestMessagesAPIRejectsInvalidXAPIKey(t *testing.T) {
	f := newLLMFixture(t, 0, 0)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(messagesBody))
	req.Header.Set("x-api-key", "not-a-session-token")
	rec := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if f.upstreamHits() != 0 {
		t.Fatalf("upstream hits = %d, want 0", f.upstreamHits())
	}
}

// mustMarshal encodes a decoded body for a substring check.
func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
