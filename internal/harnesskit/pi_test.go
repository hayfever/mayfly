package harnesskit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hayfever/mayfly/internal/llm"
	"github.com/hayfever/mayfly/internal/model"
	"github.com/hayfever/mayfly/internal/platformclient"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestPiTranslateAssistantMessage covers the assistant message Pi emits at
// message_end: text blocks become assistant messages and toolCall blocks become
// tool calls whose arguments are the serialized object.
func TestPiTranslateAssistantMessage(t *testing.T) {
	stream := NewPiStream(quietLogger())
	line := `{"type":"message_end","message":{"role":"assistant","content":[` +
		`{"type":"text","text":"Reading the diff."},` +
		`{"type":"toolCall","id":"call_1","name":"read","arguments":{"path":"main.go"}}],` +
		`"stopReason":"toolUse"}}`

	events, msgs := stream.Translate([]byte(line))
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2: %+v", len(events), events)
	}
	if events[0].Type != model.EventAssistantMessage || events[0].Text != "Reading the diff." {
		t.Fatalf("text event = %+v", events[0])
	}
	data, ok := model.DataAs[model.AssistantMessageData](events[0].Data)
	if !ok || data.FinishReason != "tool_calls" {
		t.Fatalf("finish reason = %+v, want tool_calls", events[0].Data)
	}
	if events[1].Type != model.EventToolCall {
		t.Fatalf("tool event type = %s", events[1].Type)
	}
	call, ok := model.DataAs[model.ToolCallData](events[1].Data)
	if !ok || call.Tool != "read" || call.CallID != "call_1" || call.Arguments != `{"path":"main.go"}` {
		t.Fatalf("tool call = %+v", events[1].Data)
	}

	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "assistant" || msgs[0].Content != "Reading the diff." {
		t.Fatalf("assistant message = %+v", msgs[0])
	}
	if len(msgs[1].ToolCalls) != 1 || msgs[1].ToolCalls[0].Function.Name != "read" ||
		msgs[1].ToolCalls[0].Function.Arguments != `{"path":"main.go"}` {
		t.Fatalf("tool call message = %+v", msgs[1])
	}
}

// TestPiTranslateToolExecution covers the tool execution lifecycle records.
// tool_execution_end carries the result object whose content holds the tool's
// output blocks.
func TestPiTranslateToolExecution(t *testing.T) {
	stream := NewPiStream(quietLogger())

	events, msgs := stream.Translate([]byte(`{"type":"tool_execution_start","toolCallId":"call_2","toolName":"grep","args":{"pattern":"TODO"}}`))
	if len(events) != 1 || events[0].Type != model.EventToolCall {
		t.Fatalf("start events = %+v", events)
	}
	call, ok := model.DataAs[model.ToolCallData](events[0].Data)
	if !ok || call.Tool != "grep" || call.CallID != "call_2" || call.Arguments != `{"pattern":"TODO"}` {
		t.Fatalf("start call = %+v", events[0].Data)
	}
	if len(msgs) != 0 {
		t.Fatalf("start messages = %+v, want none", msgs)
	}

	events, msgs = stream.Translate([]byte(`{"type":"tool_execution_end","toolCallId":"call_2","toolName":"grep",` +
		`"result":{"content":[{"type":"text","text":"main.go:3: // TODO"}],"details":{}},"isError":false}`))
	if len(events) != 1 || events[0].Type != model.EventToolResult {
		t.Fatalf("end events = %+v", events)
	}
	if events[0].Text != "main.go:3: // TODO" {
		t.Fatalf("result text = %q", events[0].Text)
	}
	result, ok := model.DataAs[model.ToolResultData](events[0].Data)
	if !ok || result.Tool != "grep" || result.CallID != "call_2" || result.Error {
		t.Fatalf("result = %+v", events[0].Data)
	}
	if len(msgs) != 1 || msgs[0].Role != "tool" || msgs[0].ToolCallID != "call_2" ||
		msgs[0].Content != "main.go:3: // TODO" {
		t.Fatalf("result message = %+v", msgs)
	}
}

// TestPiTranslateFailedTool covers a failed tool execution. Pi marks it with
// isError on the execution record and on the toolResult message.
func TestPiTranslateFailedTool(t *testing.T) {
	stream := NewPiStream(quietLogger())
	events, _ := stream.Translate([]byte(`{"type":"tool_execution_end","toolCallId":"call_3","toolName":"bash",` +
		`"result":{"content":[{"type":"text","text":"exit status 1"}],"details":{}},"isError":true}`))
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	result, ok := model.DataAs[model.ToolResultData](events[0].Data)
	if !ok || !result.Error {
		t.Fatalf("result = %+v, want an error", events[0].Data)
	}
	if events[0].Text != "exit status 1" {
		t.Fatalf("text = %q", events[0].Text)
	}
}

// TestPiTranslateToolResultMessage covers the toolResult message Pi emits after
// the execution records. It carries the same call and must not duplicate the
// result the execution end already reported.
func TestPiTranslateToolResultMessage(t *testing.T) {
	stream := NewPiStream(quietLogger())
	stream.Translate([]byte(`{"type":"message_end","message":{"role":"assistant","content":[` +
		`{"type":"toolCall","id":"call_4","name":"ls","arguments":{"path":"."}}],"stopReason":"toolUse"}}`))
	stream.Translate([]byte(`{"type":"tool_execution_start","toolCallId":"call_4","toolName":"ls","args":{"path":"."}}`))

	if events, _ := stream.Translate([]byte(`{"type":"tool_execution_end","toolCallId":"call_4","toolName":"ls",` +
		`"result":{"content":[{"type":"text","text":"a.go"}],"details":{}},"isError":false}`)); len(events) != 1 {
		t.Fatalf("execution end = %+v, want one event", events)
	}
	events, msgs := stream.Translate([]byte(`{"type":"message_end","message":{"role":"toolResult","toolCallId":"call_4",` +
		`"toolName":"ls","content":[{"type":"text","text":"a.go"}],"isError":false}}`))
	if len(events) != 0 || len(msgs) != 0 {
		t.Fatalf("duplicate result = %+v, %+v; want none", events, msgs)
	}
}

// TestPiTranslateToolResultWithoutExecution covers a toolResult message that
// arrives with no execution record, as a resumed or extension-driven run can
// produce. It is still recorded once.
func TestPiTranslateToolResultWithoutExecution(t *testing.T) {
	stream := NewPiStream(quietLogger())
	events, msgs := stream.Translate([]byte(`{"type":"message_end","message":{"role":"toolResult","toolCallId":"call_5",` +
		`"toolName":"read","content":[{"type":"text","text":"line one"},{"type":"text","text":"line two"}],"isError":true}}`))
	if len(events) != 1 || events[0].Type != model.EventToolResult {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Text != "line one\nline two" {
		t.Fatalf("text = %q", events[0].Text)
	}
	result, _ := model.DataAs[model.ToolResultData](events[0].Data)
	if result.CallID != "call_5" || !result.Error {
		t.Fatalf("result = %+v", events[0].Data)
	}
	if len(msgs) != 1 || msgs[0].Role != "tool" || msgs[0].ToolCallID != "call_5" {
		t.Fatalf("messages = %+v", msgs)
	}
}

// TestPiTranslateDeduplicatesToolCall covers the double report of the request.
// Pi sends the toolCall inside the assistant message and again as
// tool_execution_start, so the thread must show one tool_call per call ID.
func TestPiTranslateDeduplicatesToolCall(t *testing.T) {
	stream := NewPiStream(quietLogger())
	assistant := `{"type":"message_end","message":{"role":"assistant","content":[` +
		`{"type":"toolCall","id":"call_6","name":"edit","arguments":{"path":"a.go"}}],"stopReason":"toolUse"}}`
	if events, _ := stream.Translate([]byte(assistant)); len(events) != 1 {
		t.Fatalf("assistant events = %+v, want one", events)
	}
	events, _ := stream.Translate([]byte(`{"type":"tool_execution_start","toolCallId":"call_6","toolName":"edit","args":{"path":"a.go"}}`))
	if len(events) != 0 {
		t.Fatalf("execution start = %+v, want none", events)
	}
}

// TestPiTranslateErrors covers the failure records: a stream error, a final
// retry failure, and an agent run that ended on an errored assistant message.
func TestPiTranslateErrors(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{
			name: "stream error",
			line: `{"type":"error","reason":"error","error":"401 invalid api key"}`,
			want: "401 invalid api key",
		},
		{
			name: "retry exhausted",
			line: `{"type":"auto_retry_end","success":false,"attempt":3,"finalError":"503 overloaded"}`,
			want: "503 overloaded",
		},
		{
			name: "agent ended in error",
			line: `{"type":"agent_end","messages":[{"role":"assistant","content":[],"stopReason":"error","errorMessage":"context window exceeded"}]}`,
			want: "context window exceeded",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := NewPiStream(quietLogger())
			events, msgs := stream.Translate([]byte(tc.line))
			if len(events) != 1 || events[0].Type != model.EventError {
				t.Fatalf("events = %+v", events)
			}
			if events[0].Text != tc.want {
				t.Fatalf("text = %q, want %q", events[0].Text, tc.want)
			}
			if len(msgs) != 0 {
				t.Fatalf("messages = %+v, want none", msgs)
			}
		})
	}
}

// TestPiTranslateNonErrorAgentEnd covers a completed run. agent_end with a
// stopped assistant message is not an error, and the header, turn, and message
// bookkeeping records produce no thread event.
func TestPiTranslateNonErrorAgentEnd(t *testing.T) {
	stream := NewPiStream(quietLogger())
	lines := []string{
		`{"type":"session","version":3,"id":"abc","cwd":"/workspace"}`,
		`{"type":"agent_start"}`,
		`{"type":"turn_start"}`,
		`{"type":"message_start","message":{"role":"assistant","content":[]}}`,
		`{"type":"message_update","usage":{},"assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"Hi"}}`,
		`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"Done."}],"stopReason":"stop"}]}`,
		`{"type":"agent_settled","aborted":false}`,
	}
	for _, line := range lines {
		if events, msgs := stream.Translate([]byte(line)); len(events) != 0 || len(msgs) != 0 {
			t.Fatalf("%s produced %+v, %+v", line, events, msgs)
		}
	}
}

// TestPiTranslateUserMessageIgnored covers the echoed user message. The adapter
// writes the session prompt itself, so Pi's copy is not a model turn.
func TestPiTranslateUserMessageIgnored(t *testing.T) {
	stream := NewPiStream(quietLogger())
	events, msgs := stream.Translate([]byte(`{"type":"message_end","message":{"role":"user","content":"Review this."}}`))
	if len(events) != 0 || len(msgs) != 0 {
		t.Fatalf("user message produced %+v, %+v", events, msgs)
	}
}

// TestPiTranslateMalformed covers a line that is not JSON.
func TestPiTranslateMalformed(t *testing.T) {
	stream := NewPiStream(quietLogger())
	if events, msgs := stream.Translate([]byte(`not json`)); len(events) != 0 || len(msgs) != 0 {
		t.Fatalf("malformed line produced %+v, %+v", events, msgs)
	}
}

// TestPiResultTextShapes covers the result value shapes: Pi's wrapper object,
// a bare content block list, and an empty value.
func TestPiResultTextShapes(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"wrapper", `{"content":[{"type":"text","text":"ok"}],"details":{}}`, "ok"},
		{"bare blocks", `[{"type":"text","text":"ok"}]`, "ok"},
		{"string", `"ok"`, "ok"},
		{"empty", ``, ""},
		{"null", `null`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := piResultText(json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("piResultText(%s) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// TestReadPiEventsPostsEachEvent reads one stream through a client pointed at a
// capturing server, so the event route receives the translated events in order
// and the conversation log carries the model-visible messages.
func TestReadPiEventsPostsEachEvent(t *testing.T) {
	var mu sync.Mutex
	var posted []model.Event
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Events []struct {
				Type  string `json:"type"`
				Actor string `json:"actor"`
				Text  string `json:"text"`
			} `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		for _, e := range body.Events {
			posted = append(posted, model.Event{Type: model.EventType(e.Type), Actor: e.Actor, Text: e.Text})
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"events":[]}`))
	}))
	defer server.Close()

	client := platformclient.New(server.URL, "s1", "token")
	dir := t.TempDir()
	log, err := OpenEventLog(dir + "/events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	conv, err := OpenConversation(dir + "/conversation.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conv.Close() }()

	stream := strings.Join([]string{
		`{"type":"message_end","message":{"role":"assistant","content":[` +
			`{"type":"text","text":"Checking."},` +
			`{"type":"toolCall","id":"call_9","name":"bash","arguments":{"command":"ls"}}],"stopReason":"toolUse"}}`,
		`{"type":"tool_execution_start","toolCallId":"call_9","toolName":"bash","args":{"command":"ls"}}`,
		`{"type":"tool_execution_end","toolCallId":"call_9","toolName":"bash","result":{"content":[{"type":"text","text":"a.txt"}],"details":{}},"isError":false}`,
	}, "\n")
	ReadPiEvents(context.Background(), bytes.NewReader([]byte(stream)), client, log, conv, quietLogger())

	mu.Lock()
	defer mu.Unlock()
	want := []model.EventType{model.EventAssistantMessage, model.EventToolCall, model.EventToolResult}
	if len(posted) != len(want) {
		t.Fatalf("posted %d events, want %d: %+v", len(posted), len(want), posted)
	}
	for i, typ := range want {
		if posted[i].Type != typ {
			t.Fatalf("event %d = %s, want %s", i, posted[i].Type, typ)
		}
	}
}

// TestReadPiEventsRecordsConversation covers the conversation the bundle
// carries: the assistant text, the tool call, and the tool result, in order.
func TestReadPiEventsRecordsConversation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"events":[]}`))
	}))
	defer server.Close()

	client := platformclient.New(server.URL, "s1", "token")
	dir := t.TempDir()
	log, err := OpenEventLog(dir + "/events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	convPath := dir + "/conversation.jsonl"
	conv, err := OpenConversation(convPath)
	if err != nil {
		t.Fatal(err)
	}

	stream := strings.Join([]string{
		`{"type":"message_end","message":{"role":"assistant","content":[` +
			`{"type":"text","text":"Checking."},` +
			`{"type":"toolCall","id":"call_10","name":"read","arguments":{"path":"a.go"}}],"stopReason":"toolUse"}}`,
		`{"type":"tool_execution_end","toolCallId":"call_10","toolName":"read","result":{"content":[{"type":"text","text":"package main"}],"details":{}},"isError":false}`,
	}, "\n")
	ReadPiEvents(context.Background(), bytes.NewReader([]byte(stream)), client, log, conv, quietLogger())
	if err := conv.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := readFileIfExists(convPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("conversation has %d messages, want 3: %s", len(lines), raw)
	}
	var msgs []llm.Message
	for _, line := range lines {
		var msg llm.Message
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, msg)
	}
	if msgs[0].Role != "assistant" || msgs[0].Content != "Checking." {
		t.Fatalf("message 0 = %+v", msgs[0])
	}
	if len(msgs[1].ToolCalls) != 1 || msgs[1].ToolCalls[0].ID != "call_10" {
		t.Fatalf("message 1 = %+v", msgs[1])
	}
	if msgs[2].Role != "tool" || msgs[2].ToolCallID != "call_10" || msgs[2].Content != "package main" {
		t.Fatalf("message 2 = %+v", msgs[2])
	}
}

// TestPiFinishReason covers the mapping from Pi's stop reasons to the values
// the thread records.
func TestPiFinishReason(t *testing.T) {
	cases := map[string]string{
		"stop":    "stop",
		"toolUse": "tool_calls",
		"length":  "length",
		"":        "stop",
		"error":   "error",
	}
	for in, want := range cases {
		if got := piFinishReason(in); got != want {
			t.Fatalf("piFinishReason(%q) = %q, want %q", in, got, want)
		}
	}
}
