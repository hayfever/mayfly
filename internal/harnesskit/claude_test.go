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

// TestTranslateClaudeLine covers the three stream-json shapes the adapter maps:
// an assistant text block, an assistant tool_use block, and a user tool_result
// block.
func TestTranslateClaudeLine(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	cases := []struct {
		name string
		line string
		want []model.Event
	}{
		{
			name: "text",
			line: `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Hello."}]}}`,
			want: []model.Event{{Type: model.EventAssistantMessage, Actor: "agent", Text: "Hello."}},
		},
		{
			name: "tool_use",
			line: `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"/workspace/a.go"}}]}}`,
			want: []model.Event{{Type: model.EventToolCall, Actor: "agent",
				Data: model.ToolCallData{Tool: "Read", CallID: "toolu_1", Arguments: `{"file_path":"/workspace/a.go"}`}}},
		},
		{
			name: "tool_result",
			line: `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"package main"}]}]}}`,
			want: []model.Event{{Type: model.EventToolResult, Actor: "agent", Text: "package main",
				Data: model.ToolResultData{Tool: "", CallID: "toolu_1", Error: false}}},
		},
		{
			// A failed tool is marked on the block, not the top-level event.
			name: "failed tool_result",
			line: `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","is_error":true,"content":"exit status 1"}]}}`,
			want: []model.Event{{Type: model.EventToolResult, Actor: "agent", Text: "exit status 1",
				Data: model.ToolResultData{Tool: "", CallID: "toolu_2", Error: true}}},
		},
		{
			name: "unknown type",
			line: `{"type":"system","subtype":"init"}`,
			want: nil,
		},
		{
			name: "result error",
			line: `{"type":"result","is_error":true,"result":"API error"}`,
			want: []model.Event{{Type: model.EventError, Actor: "agent", Text: "API error"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TranslateClaudeLine([]byte(tc.line), logger)
			if len(got) != len(tc.want) {
				t.Fatalf("events = %d, want %d: %+v", len(got), len(tc.want), got)
			}
			for i := range got {
				if got[i].Type != tc.want[i].Type || got[i].Text != tc.want[i].Text {
					t.Fatalf("event %d = %+v, want %+v", i, got[i], tc.want[i])
				}
				if wantData, ok := tc.want[i].Data.(model.ToolResultData); ok {
					gotData, _ := model.DataAs[model.ToolResultData](got[i].Data)
					if gotData.CallID != wantData.CallID {
						t.Fatalf("event %d call_id = %q, want %q", i, gotData.CallID, wantData.CallID)
					}
					if gotData.Error != wantData.Error {
						t.Fatalf("event %d error = %v, want %v", i, gotData.Error, wantData.Error)
					}
				}
			}
		})
	}
}

// TestToolResultContentShapes covers a tool_result content value that is a
// string and one that is a block list.
func TestToolResultContentShapes(t *testing.T) {
	if got := toolResultContent(json.RawMessage(`"plain text"`)); got != "plain text" {
		t.Fatalf("string content = %q", got)
	}
	if got := toolResultContent(json.RawMessage(`[{"type":"text","text":"one"},{"type":"text","text":"two"}]`)); got != "one\ntwo" {
		t.Fatalf("block content = %q", got)
	}
	if got := toolResultContent(nil); got != "" {
		t.Fatalf("nil content = %q", got)
	}
}

// TestReadClaudeEventsPostsEachEvent reads one stream through a client pointed
// at a capturing server, so the event route receives the translated events in
// order.
func TestReadClaudeEventsPostsEachEvent(t *testing.T) {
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
	logPath := t.TempDir() + "/events.jsonl"
	log, err := OpenEventLog(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()

	stream := strings.Join([]string{
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Checking."}]}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Bash","input":{"command":"ls"}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"a.txt"}]}}`,
	}, "\n")
	ReadClaudeEvents(context.Background(), bytes.NewReader([]byte(stream)), client, log, nil, logger)

	mu.Lock()
	defer mu.Unlock()
	if len(posted) != 3 {
		t.Fatalf("posted %d events, want 3: %+v", len(posted), posted)
	}
	wantTypes := []model.EventType{model.EventAssistantMessage, model.EventToolCall, model.EventToolResult}
	for i, want := range wantTypes {
		if posted[i].Type != want {
			t.Fatalf("event %d = %s, want %s", i, posted[i].Type, want)
		}
	}
}

// TestMessagesFromClaudeLine covers the conversation record the bundle carries.
// Without it the transcript route reports zero messages for a session that
// ran, because the adapter never wrote conversation.jsonl.
func TestMessagesFromClaudeLine(t *testing.T) {
	got := MessagesFromClaudeLine([]byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Checking."}]}}`))
	if len(got) != 1 || got[0].Role != "assistant" || got[0].Content != "Checking." {
		t.Fatalf("text message = %+v", got)
	}
	got = MessagesFromClaudeLine([]byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]}}`))
	if len(got) != 1 || len(got[0].ToolCalls) != 1 || got[0].ToolCalls[0].Function.Name != "Bash" {
		t.Fatalf("tool call = %+v", got)
	}
	got = MessagesFromClaudeLine([]byte(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.txt"}]}}`))
	if len(got) != 1 || got[0].Role != "tool" || got[0].ToolCallID != "toolu_1" || got[0].Content != "a.txt" {
		t.Fatalf("tool result = %+v", got)
	}
	if got := MessagesFromClaudeLine([]byte(`{"type":"system"}`)); got != nil {
		t.Fatalf("system line produced messages: %+v", got)
	}
}

// TestMessagesFromClaudeLineRoles covers the role of a text block. A user
// event carries text the human or the control plane sent, so recording it as
// assistant text attributes the request to the model. Only an assistant event
// produces assistant text and tool calls.
func TestMessagesFromClaudeLineRoles(t *testing.T) {
	cases := []struct {
		name string
		line string
		want []llm.Message
	}{
		{
			name: "user text stays user",
			line: `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Run the tests."}]}}`,
			want: []llm.Message{{Role: "user", Content: "Run the tests."}},
		},
		{
			name: "assistant text stays assistant",
			line: `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Running them."}]}}`,
			want: []llm.Message{{Role: "assistant", Content: "Running them."}},
		},
		{
			name: "user tool result stays tool",
			line: `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_3","content":"ok"}]}}`,
			want: []llm.Message{{Role: "tool", ToolCallID: "toolu_3", Content: "ok"}},
		},
		{
			name: "user tool_use is dropped",
			line: `{"type":"user","message":{"role":"user","content":[{"type":"tool_use","id":"toolu_4","name":"Bash","input":{"command":"ls"}}]}}`,
			want: nil,
		},
		{
			name: "assistant tool_result is dropped",
			line: `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_result","tool_use_id":"toolu_5","content":"ok"}]}}`,
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MessagesFromClaudeLine([]byte(tc.line))
			if len(got) != len(tc.want) {
				t.Fatalf("messages = %d, want %d: %+v", len(got), len(tc.want), got)
			}
			for i := range got {
				if got[i].Role != tc.want[i].Role || got[i].Content != tc.want[i].Content || got[i].ToolCallID != tc.want[i].ToolCallID {
					t.Fatalf("message %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestConversationLogRoundTrip writes a message and decodes the file it wrote.
func TestConversationLogRoundTrip(t *testing.T) {
	path := t.TempDir() + "/conversation.jsonl"
	log, err := OpenConversation(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Append(llm.Message{Role: "assistant", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got llm.Message
	if err := json.Unmarshal(bytes.TrimSpace(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.Role != "assistant" || got.Content != "hi" {
		t.Fatalf("message = %+v", got)
	}
}
