package harnesskit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/hayfever/mayfly/internal/llm"
	"github.com/hayfever/mayfly/internal/model"
	"github.com/hayfever/mayfly/internal/platformclient"
)

// TestTranslateCodexLine covers the item shapes `codex exec --json` emits: a
// started command, its completion, and a completed agent message.
func TestTranslateCodexLine(t *testing.T) {
	cases := []struct {
		name string
		line string
		want []model.EventType
	}{
		{
			name: "command started is a tool call",
			line: `{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"ls","status":"in_progress"}}`,
			want: []model.EventType{model.EventToolCall},
		},
		{
			name: "command completed is a tool result",
			line: `{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"a.txt","exit_code":0,"status":"completed"}}`,
			want: []model.EventType{model.EventToolResult},
		},
		{
			name: "agent message is an assistant message",
			line: `{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"done"}}`,
			want: []model.EventType{model.EventAssistantMessage},
		},
		{
			name: "mcp call reports the call and its result",
			line: `{"type":"item.completed","item":{"id":"item_3","type":"mcp_tool_call","server":"github","tool":"search","arguments":{"q":"x"},"result":"ok"}}`,
			want: []model.EventType{model.EventToolCall, model.EventToolResult},
		},
		{
			name: "turn failure is an error",
			line: `{"type":"turn.failed","error":{"message":"model unavailable"}}`,
			want: []model.EventType{model.EventError},
		},
		{
			name: "top-level error is an error",
			line: `{"type":"error","message":"boom"}`,
			want: []model.EventType{model.EventError},
		},
		{
			name: "thread start carries no event",
			line: `{"type":"thread.started","thread_id":"t1"}`,
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := TranslateCodexLine([]byte(tc.line), nil)
			if len(events) != len(tc.want) {
				t.Fatalf("events = %d, want %d: %+v", len(events), len(tc.want), events)
			}
			for i, want := range tc.want {
				if events[i].Type != want {
					t.Fatalf("event %d = %s, want %s", i, events[i].Type, want)
				}
			}
		})
	}
}

// TestTranslateCodexCommandData covers the fields of a command tool call and
// its result: the call id, the JSON command arguments, and the failure flag a
// non-zero exit code sets.
func TestTranslateCodexCommandData(t *testing.T) {
	events := TranslateCodexLine([]byte(`{"type":"item.started","item":{"id":"item_7","type":"command_execution","command":"make test","status":"in_progress"}}`), nil)
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	call, ok := model.DataAs[model.ToolCallData](events[0].Data)
	if !ok {
		t.Fatalf("event data is not a tool call: %+v", events[0].Data)
	}
	if call.Tool != "command_execution" || call.CallID != "item_7" {
		t.Fatalf("call = %+v", call)
	}
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
		t.Fatalf("arguments %q: %v", call.Arguments, err)
	}
	if args.Command != "make test" {
		t.Fatalf("command = %q", args.Command)
	}

	events = TranslateCodexLine([]byte(`{"type":"item.completed","item":{"id":"item_7","type":"command_execution","aggregated_output":"FAIL","exit_code":1,"status":"completed"}}`), nil)
	result, ok := model.DataAs[model.ToolResultData](events[0].Data)
	if !ok {
		t.Fatalf("event data is not a tool result: %+v", events[0].Data)
	}
	if result.Tool != "command_execution" || result.CallID != "item_7" || !result.Error {
		t.Fatalf("result = %+v", result)
	}
	if events[0].Text != "FAIL" {
		t.Fatalf("text = %q", events[0].Text)
	}

	events = TranslateCodexLine([]byte(`{"type":"item.completed","item":{"id":"item_8","type":"command_execution","status":"failed"}}`), nil)
	result, ok = model.DataAs[model.ToolResultData](events[0].Data)
	if !ok {
		t.Fatalf("event data is not a tool result: %+v", events[0].Data)
	}
	if !result.Error {
		t.Fatalf("failed status did not mark the result an error: %+v", result)
	}
}

// TestTranslateCodexMCPToolName covers the MCP tool name: the server and tool
// when both are present, then the tool alone, then the generic item type.
func TestTranslateCodexMCPToolName(t *testing.T) {
	cases := []struct{ line, want string }{
		{`{"type":"item.completed","item":{"id":"i","type":"mcp_tool_call","server":"github","tool":"search"}}`, "github.search"},
		{`{"type":"item.completed","item":{"id":"i","type":"mcp_tool_call","tool":"search"}}`, "search"},
		{`{"type":"item.completed","item":{"id":"i","type":"mcp_tool_call"}}`, "mcp_tool_call"},
	}
	for _, tc := range cases {
		events := TranslateCodexLine([]byte(tc.line), nil)
		call, ok := model.DataAs[model.ToolCallData](events[0].Data)
		if !ok {
			t.Fatalf("event data is not a tool call: %+v", events[0].Data)
		}
		if call.Tool != tc.want {
			t.Fatalf("tool = %q, want %q", call.Tool, tc.want)
		}
	}
}

// TestTranslateCodexLineRejectsNonJSON keeps a broken line from stopping the
// stream.
func TestTranslateCodexLineRejectsNonJSON(t *testing.T) {
	if events := TranslateCodexLine([]byte("not json"), nil); events != nil {
		t.Fatalf("events = %+v", events)
	}
}

// TestMessagesFromCodexLine covers the conversation record the bundle carries.
// A completed command becomes the assistant call and its tool result; a
// completed agent message becomes assistant text.
func TestMessagesFromCodexLine(t *testing.T) {
	got := MessagesFromCodexLine([]byte(`{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"a.txt","exit_code":0}}`))
	if len(got) != 2 {
		t.Fatalf("messages = %+v", got)
	}
	if got[0].Role != "assistant" || len(got[0].ToolCalls) != 1 {
		t.Fatalf("call message = %+v", got[0])
	}
	if got[0].ToolCalls[0].ID != "item_1" || got[0].ToolCalls[0].Function.Name != "command_execution" {
		t.Fatalf("tool call = %+v", got[0].ToolCalls[0])
	}
	if got[1].Role != "tool" || got[1].ToolCallID != "item_1" || got[1].Content != "a.txt" {
		t.Fatalf("tool result = %+v", got[1])
	}

	got = MessagesFromCodexLine([]byte(`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"done"}}`))
	if len(got) != 1 || got[0].Role != "assistant" || got[0].Content != "done" {
		t.Fatalf("assistant message = %+v", got)
	}

	for _, line := range []string{
		`{"type":"thread.started"}`,
		`{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"ls"}}`,
		`{"type":"turn.failed","error":{"message":"boom"}}`,
		`not json`,
	} {
		if msgs := MessagesFromCodexLine([]byte(line)); msgs != nil {
			t.Fatalf("%s produced messages: %+v", line, msgs)
		}
	}
}

// TestReadCodexEventsPostsEachEvent reads one stream through a client pointed
// at a capturing server, so the event route receives the translated events in
// order and the conversation log records the model-visible messages.
func TestReadCodexEventsPostsEachEvent(t *testing.T) {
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
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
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
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"ls","status":"in_progress"}}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"a.txt","exit_code":0,"status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"done"}}`,
	}, "\n")
	ReadCodexEvents(context.Background(), bytes.NewReader([]byte(stream)), client, log, conv, logger)

	mu.Lock()
	defer mu.Unlock()
	wantTypes := []model.EventType{model.EventToolCall, model.EventToolResult, model.EventAssistantMessage}
	if len(posted) != len(wantTypes) {
		t.Fatalf("posted %d events, want %d: %+v", len(posted), len(wantTypes), posted)
	}
	for i, want := range wantTypes {
		if posted[i].Type != want {
			t.Fatalf("event %d = %s, want %s", i, posted[i].Type, want)
		}
	}

	raw, err := os.ReadFile(dir + "/conversation.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var messages []llm.Message
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var m llm.Message
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		messages = append(messages, m)
	}
	if len(messages) != 3 {
		t.Fatalf("conversation = %+v", messages)
	}
	if messages[0].Role != "assistant" || messages[1].Role != "tool" || messages[2].Content != "done" {
		t.Fatalf("conversation = %+v", messages)
	}
}
