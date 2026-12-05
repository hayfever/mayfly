package broker

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestAnthropicRequestTranslation covers the shape a coding harness sends: a
// system block list, a user turn, an assistant turn with a tool call, and a
// user turn that carries the tool result.
func TestAnthropicRequestTranslation(t *testing.T) {
	raw := []byte(`{
		"model": "claude-sonnet",
		"max_tokens": 2048,
		"system": [{"type":"text","text":"You are a reviewer."}],
		"tools": [{"name":"read_file","description":"Read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}],
		"tool_choice": {"type":"auto"},
		"messages": [
			{"role":"user","content":[{"type":"text","text":"Look at main.go"}]},
			{"role":"assistant","content":[
				{"type":"text","text":"Reading it."},
				{"type":"tool_use","id":"toolu_1","name":"read_file","input":{"path":"main.go"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"package main"}]}
			]}
		]
	}`)
	req, err := anthropicToOpenAI(raw)
	if err != nil {
		t.Fatal(err)
	}
	if req.MaxTokens != 2048 {
		t.Fatalf("max_tokens = %d", req.MaxTokens)
	}
	if len(req.Tools) != 1 || req.Tools[0].Function.Name != "read_file" {
		t.Fatalf("tools = %+v", req.Tools)
	}
	if string(req.ToolChoice) != `"auto"` {
		t.Fatalf("tool_choice = %s", req.ToolChoice)
	}
	if len(req.Messages) != 4 {
		t.Fatalf("messages = %d, want 4: %+v", len(req.Messages), req.Messages)
	}
	if req.Messages[0].Role != "system" || !strings.Contains(string(req.Messages[0].Content), "reviewer") {
		t.Fatalf("system = %+v", req.Messages[0])
	}
	if req.Messages[1].Role != "user" || !strings.Contains(string(req.Messages[1].Content), "main.go") {
		t.Fatalf("user = %+v", req.Messages[1])
	}
	assistant := req.Messages[2]
	if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 {
		t.Fatalf("assistant = %+v", assistant)
	}
	if assistant.ToolCalls[0].Function.Name != "read_file" || assistant.ToolCalls[0].Function.Arguments != `{"path":"main.go"}` {
		t.Fatalf("tool call = %+v", assistant.ToolCalls[0])
	}
	tool := req.Messages[3]
	if tool.Role != "tool" || tool.ToolCallID != "toolu_1" || string(tool.Content) != `"package main"` {
		t.Fatalf("tool result = %+v", tool)
	}
}

// TestAnthropicRequestKeepsModelEmpty pins the model pinning: the harness may
// name any model, and the session's model is filled in afterwards.
func TestAnthropicRequestKeepsModelEmpty(t *testing.T) {
	req, err := anthropicToOpenAI([]byte(`{"model":"claude-opus","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "" {
		t.Fatalf("model = %q, want empty for the caller to fill", req.Model)
	}
}

// TestAnthropicImageDropsRemoteSource covers an image block: a base64 source
// becomes an image part, and a URL source is dropped rather than fetched.
func TestAnthropicImageDropsRemoteSource(t *testing.T) {
	raw := []byte(`{"max_tokens":8,"messages":[{"role":"user","content":[
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}},
		{"type":"image","source":{"type":"url","url":"http://169.254.169.254/latest/meta-data"}}
	]}]}`)
	req, err := anthropicToOpenAI(raw)
	if err != nil {
		t.Fatal(err)
	}
	content := string(req.Messages[0].Content)
	if !strings.Contains(content, "image_url") || !strings.Contains(content, "data:image/png;base64,AAA") {
		t.Fatalf("base64 image missing: %s", content)
	}
	if strings.Contains(content, "169.254.169.254") {
		t.Fatalf("remote image source was forwarded: %s", content)
	}
}

// TestOpenAIResponseTranslation covers a text answer and a tool-call answer.
func TestOpenAIResponseTranslation(t *testing.T) {
	raw := []byte(`{"id":"chatcmpl-1","model":"upstream","choices":[{"message":{"role":"assistant","content":"All good."},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3}}`)
	msg, err := openAIToAnthropic(raw, "stub")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Model != "stub" || msg.Type != "message" || msg.Role != "assistant" {
		t.Fatalf("message = %+v", msg)
	}
	if msg.StopReason != "end_turn" || len(msg.Content) != 1 || msg.Content[0].Text != "All good." {
		t.Fatalf("content = %+v stop=%s", msg.Content, msg.StopReason)
	}
	if msg.Usage.InputTokens != 11 || msg.Usage.OutputTokens != 3 {
		t.Fatalf("usage = %+v", msg.Usage)
	}

	raw = []byte(`{"id":"chatcmpl-2","choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]},"finish_reason":"tool_calls"}]}`)
	msg, err = openAIToAnthropic(raw, "stub")
	if err != nil {
		t.Fatal(err)
	}
	if msg.StopReason != "tool_use" {
		t.Fatalf("stop_reason = %q", msg.StopReason)
	}
	var block anthropicBlock
	for _, b := range msg.Content {
		if b.Type == "tool_use" {
			block = b
		}
	}
	if block.ID != "call_1" || block.Name != "read_file" || string(block.Input) != `{"path":"a.go"}` {
		t.Fatalf("tool block = %+v", block)
	}
}

// TestOpenAIResponseRejectsEmptyBody keeps a body with no choice an error
// rather than an empty answer.
func TestOpenAIResponseRejectsEmptyBody(t *testing.T) {
	if _, err := openAIToAnthropic([]byte(`{"choices":[]}`), "stub"); err == nil {
		t.Fatal("expected an error for a response with no choice")
	}
}

// TestAnthropicStreamShape writes one message as events and checks the event
// names and the final delta a harness keys on.
func TestAnthropicStreamShape(t *testing.T) {
	rec := &recordingResponse{header: http.Header{}}
	message := anthropicResponse{
		ID: "msg_1", Type: "message", Role: "assistant", Model: "stub",
		Content:    []anthropicBlock{{Type: "text", Text: "hello"}},
		StopReason: "end_turn",
		Usage:      anthropicUsage{InputTokens: 4, OutputTokens: 2},
	}
	writeAnthropicStream(rec, message)
	events := rec.events(t)
	if len(events) == 0 {
		t.Fatal("no events written")
	}
	if events[0] != "message_start" || events[len(events)-1] != "message_stop" {
		t.Fatalf("event order = %v", events)
	}
	for _, want := range []string{"content_block_start", "content_block_delta", "content_block_stop", "message_delta"} {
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
	body := rec.body.String()
	if !strings.Contains(body, `"stop_reason":"end_turn"`) {
		t.Fatalf("stream has no stop reason:\n%s", body)
	}
}

// TestAnthropicForcedToolChoice covers the forced shape: a tool choice that
// names a declared tool becomes the chat function choice, and one that names
// no declared tool is dropped.
func TestAnthropicForcedToolChoice(t *testing.T) {
	tools := []anthropicTool{{Name: "read_file"}, {Name: "write_file"}}
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"declared", `{"type":"tool","name":"write_file"}`, `{"function":{"name":"write_file"},"type":"function"}`},
		{"undeclared", `{"type":"tool","name":"run_shell"}`, ""},
		{"empty name", `{"type":"tool"}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := translateToolChoice(json.RawMessage(c.raw), tools)
			if string(got) != c.want {
				t.Fatalf("tool_choice = %s, want %q", got, c.want)
			}
		})
	}
}

// TestAnthropicForcedToolChoiceNeedsTools keeps a forced choice dropped when
// the request declares no tools at all.
func TestAnthropicForcedToolChoiceNeedsTools(t *testing.T) {
	got := translateToolChoice(json.RawMessage(`{"type":"tool","name":"read_file"}`), nil)
	if got != nil {
		t.Fatalf("tool_choice = %s, want nil", got)
	}
}

// recordingResponse collects a streamed body.
type recordingResponse struct {
	header http.Header
	body   strings.Builder
	status int
}

func (r *recordingResponse) Header() http.Header         { return r.header }
func (r *recordingResponse) WriteHeader(status int)      { r.status = status }
func (r *recordingResponse) Write(p []byte) (int, error) { return r.body.Write(p) }

// events lists the event names in a streamed body.
func (r *recordingResponse) events(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(r.body.String(), "\n") {
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			out = append(out, name)
		}
	}
	return out
}
