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
	ReadClaudeEvents(context.Background(), bytes.NewReader([]byte(stream)), client, log, logger)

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
