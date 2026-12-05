package harnesskit

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/hayfever/mayfly/internal/model"
	"github.com/hayfever/mayfly/internal/platformclient"
)

// claudeEvent is one line of Claude Code's --output-format stream-json output.
type claudeEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Message *struct {
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			ID   string `json:"id"`
			Name string `json:"name"`
			// Input is an object; a tool_result names its call in ToolUseID and
			// carries its text in Content.
			Input     json.RawMessage `json:"input"`
			Content   json.RawMessage `json:"content"`
			ToolUseID string          `json:"tool_use_id"`
		} `json:"content"`
	} `json:"message"`
	IsError bool   `json:"is_error"`
	Result  string `json:"result"`
	Error   string `json:"error"`
}

// ReadClaudeEvents translates Claude Code's JSONL stream into Mayfly thread
// events. It posts each event and mirrors it to the local log.
func ReadClaudeEvents(ctx context.Context, r io.Reader, client *platformclient.Client, events *EventLog, logger *slog.Logger) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		for _, ev := range TranslateClaudeLine(line, logger) {
			ev.Time = time.Now().UTC()
			if err := client.Emit(ctx, ev); err != nil {
				logger.Warn("post event", "type", ev.Type, "error", err)
			}
			_ = events.Write(ev)
		}
	}
	if err := sc.Err(); err != nil {
		logger.Warn("read claude stream", "error", err)
	}
}

// TranslateClaudeLine turns one stream-json line into zero or more Mayfly
// events. It reads only the fields the protocol carries; an unknown type
// produces no event.
func TranslateClaudeLine(line []byte, logger *slog.Logger) []model.Event {
	var ev claudeEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		if logger != nil {
			logger.Warn("claude stream line is not JSON", "error", err)
		}
		return nil
	}
	var out []model.Event
	switch ev.Type {
	case "assistant":
		if ev.Message == nil {
			return nil
		}
		for _, block := range ev.Message.Content {
			switch block.Type {
			case "text":
				out = append(out, model.Event{
					Type:  model.EventAssistantMessage,
					Actor: "agent",
					Text:  block.Text,
					Data:  model.AssistantMessageData{FinishReason: "stop"},
				})
			case "tool_use":
				args := "{}"
				if len(block.Input) > 0 {
					args = string(block.Input)
				}
				out = append(out, model.Event{
					Type:  model.EventToolCall,
					Actor: "agent",
					Data:  model.ToolCallData{Tool: block.Name, CallID: block.ID, Arguments: args},
				})
			}
		}
	case "user":
		// A tool result comes back as a user turn holding tool_result blocks.
		if ev.Message == nil {
			return nil
		}
		for _, block := range ev.Message.Content {
			if block.Type != "tool_result" {
				continue
			}
			out = append(out, model.Event{
				Type:  model.EventToolResult,
				Actor: "agent",
				Text:  toolResultContent(block.Content),
				Data:  model.ToolResultData{Tool: block.Name, CallID: block.ToolUseID, Error: ev.IsError},
			})
		}
	case "result":
		if ev.IsError {
			out = append(out, model.Event{
				Type:  model.EventError,
				Actor: "agent",
				Text:  firstNonEmpty(ev.Error, ev.Result),
			})
		}
	}
	return out
}

// toolResultContent flattens a tool_result content value, which is a string or
// a list of blocks, into the text the thread shows.
func toolResultContent(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			return text
		}
		return trimmed
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return trimmed
	}
	var out []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			out = append(out, b.Text)
		}
	}
	return strings.Join(out, "\n")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
