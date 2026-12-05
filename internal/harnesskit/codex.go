package harnesskit

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/hayfever/mayfly/internal/llm"
	"github.com/hayfever/mayfly/internal/model"
	"github.com/hayfever/mayfly/internal/platformclient"
)

// codexEvent is one line of `codex exec --json` output. The event type decides
// which fields matter; item carries the command, message, or MCP call.
type codexEvent struct {
	Type  string      `json:"type"`
	Item  *codexItem  `json:"item"`
	Error *codexError `json:"error"`
	// Message is the text of a top-level error event.
	Message string `json:"message"`
}

// codexError is the error object a failed turn or MCP call carries.
type codexError struct {
	Message string `json:"message"`
}

// codexItem is one item a Codex event reports: a shell command, an agent
// message, or an MCP tool call.
type codexItem struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Command  string `json:"command"`
	Text     string `json:"text"`
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
	// AggregatedOutput is the combined stdout and stderr of a command.
	AggregatedOutput string `json:"aggregated_output"`
	// MCP tool call fields.
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    json.RawMessage `json:"result"`
	Error     *codexError     `json:"error"`
}

// ReadCodexEvents translates `codex exec --json` JSONL output into Mayfly
// thread events. It posts each event, mirrors it to the local log, and records
// the model-visible message when conv is non-nil so the bundle carries the
// conversation the transcript reads.
func ReadCodexEvents(ctx context.Context, r io.Reader, client *platformclient.Client, events *EventLog, conv *ConversationLog, logger *slog.Logger) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		for _, msg := range MessagesFromCodexLine(line) {
			if conv != nil {
				if err := conv.Append(msg); err != nil {
					logger.Warn("record conversation", "error", err)
				}
			}
		}
		for _, ev := range TranslateCodexLine(line, logger) {
			ev.Time = time.Now().UTC()
			if err := client.Emit(ctx, ev); err != nil {
				logger.Warn("post event", "type", ev.Type, "error", err)
			}
			_ = events.Write(ev)
		}
	}
	if err := sc.Err(); err != nil {
		logger.Warn("read codex stream", "error", err)
	}
}

// TranslateCodexLine turns one JSONL line into zero or more Mayfly events. The
// item type decides the event: a started command is a tool call, a completed
// command is its result, a completed agent message is the assistant reply, and
// a failed turn is an error. A line this build does not model produces none.
func TranslateCodexLine(line []byte, logger *slog.Logger) []model.Event {
	var ev codexEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		if logger != nil {
			logger.Warn("codex stream line is not JSON", "error", err)
		}
		return nil
	}
	switch ev.Type {
	case "item.started":
		// A started command is the tool call; its completion carries the
		// result. A started MCP call is reported with its completion so the
		// call and the result stay together.
		if ev.Item == nil || ev.Item.Type != "command_execution" {
			return nil
		}
		return []model.Event{{
			Type:  model.EventToolCall,
			Actor: "agent",
			Data: model.ToolCallData{
				Tool:      "command_execution",
				CallID:    ev.Item.ID,
				Arguments: codexCommandArguments(ev.Item),
			},
		}}
	case "item.completed":
		if ev.Item == nil {
			return nil
		}
		switch ev.Item.Type {
		case "command_execution":
			return []model.Event{{
				Type:  model.EventToolResult,
				Actor: "agent",
				Text:  ev.Item.AggregatedOutput,
				Data: model.ToolResultData{
					Tool:   "command_execution",
					CallID: ev.Item.ID,
					Error:  codexCommandFailed(ev.Item),
				},
			}}
		case "mcp_tool_call":
			// A completed MCP call reports both the invocation and its outcome.
			tool := codexMCPToolName(ev.Item)
			return []model.Event{
				{
					Type:  model.EventToolCall,
					Actor: "agent",
					Data: model.ToolCallData{
						Tool:      tool,
						CallID:    ev.Item.ID,
						Arguments: codexMCPArguments(ev.Item),
					},
				},
				{
					Type:  model.EventToolResult,
					Actor: "agent",
					Text:  codexMCPResultText(ev.Item),
					Data: model.ToolResultData{
						Tool:   tool,
						CallID: ev.Item.ID,
						Error:  ev.Item.Error != nil || ev.Item.Status == "failed",
					},
				},
			}
		case "agent_message":
			return []model.Event{{
				Type:  model.EventAssistantMessage,
				Actor: "agent",
				Text:  ev.Item.Text,
				Data:  model.AssistantMessageData{FinishReason: "stop"},
			}}
		}
	case "turn.failed":
		text := ev.Message
		if ev.Error != nil {
			text = ev.Error.Message
		}
		return []model.Event{{Type: model.EventError, Actor: "agent", Text: text}}
	case "error":
		text := ev.Message
		if text == "" {
			text = codexErrorText(ev.Error)
		}
		return []model.Event{{Type: model.EventError, Actor: "agent", Text: text}}
	}
	return nil
}

// codexErrorText reads an error object's message.
func codexErrorText(err *codexError) string {
	if err == nil {
		return ""
	}
	return err.Message
}

// codexCommandArguments encodes a command execution's arguments as the JSON
// object a tool call carries.
func codexCommandArguments(item *codexItem) string {
	raw, err := json.Marshal(map[string]string{"command": item.Command})
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// codexCommandFailed reports whether a finished command failed. A non-zero exit
// code is a failure even when the status reads completed.
func codexCommandFailed(item *codexItem) bool {
	if item.Status == "failed" {
		return true
	}
	return item.ExitCode != nil && *item.ExitCode != 0
}

// codexMCPToolName names an MCP call by its tool, or by the server and tool when
// both are present.
func codexMCPToolName(item *codexItem) string {
	switch {
	case item.Server != "" && item.Tool != "":
		return item.Server + "." + item.Tool
	case item.Tool != "":
		return item.Tool
	default:
		return "mcp_tool_call"
	}
}

// codexMCPArguments returns an MCP call's arguments as a JSON object.
func codexMCPArguments(item *codexItem) string {
	trimmed := strings.TrimSpace(string(item.Arguments))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	return trimmed
}

// codexMCPResultText flattens an MCP call result, which the protocol carries as
// a string, a part list, or an arbitrary JSON value.
func codexMCPResultText(item *codexItem) string {
	if item.Error != nil && item.Error.Message != "" {
		return item.Error.Message
	}
	trimmed := strings.TrimSpace(string(item.Result))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(item.Result, &text); err == nil {
		return text
	}
	if text := contentTextParts(item.Result); text != "" {
		return text
	}
	return trimmed
}

// contentTextParts reads a content value that is a list of parts, keeping the
// text parts. It is the MCP result shape, which carries text or images.
func contentTextParts(raw json.RawMessage) string {
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// MessagesFromCodexLine returns the model-visible messages one JSONL line
// stands for, so the bundle records the conversation. A completed command is
// recorded as the assistant tool call that requested it plus its result, and a
// completed agent message is assistant text. A started item and a turn event
// carry no model-visible message of their own.
func MessagesFromCodexLine(line []byte) []llm.Message {
	var ev codexEvent
	if err := json.Unmarshal(line, &ev); err != nil || ev.Item == nil {
		return nil
	}
	if ev.Type != "item.completed" {
		return nil
	}
	switch ev.Item.Type {
	case "command_execution":
		return []llm.Message{
			{Role: "assistant", ToolCalls: []llm.ToolCall{{
				ID:   ev.Item.ID,
				Type: "function",
				Function: llm.FunctionCall{
					Name:      "command_execution",
					Arguments: codexCommandArguments(ev.Item),
				},
			}}},
			{Role: "tool", ToolCallID: ev.Item.ID, Content: ev.Item.AggregatedOutput},
		}
	case "mcp_tool_call":
		return []llm.Message{
			{Role: "assistant", ToolCalls: []llm.ToolCall{{
				ID:   ev.Item.ID,
				Type: "function",
				Function: llm.FunctionCall{
					Name:      codexMCPToolName(ev.Item),
					Arguments: codexMCPArguments(ev.Item),
				},
			}}},
			{Role: "tool", ToolCallID: ev.Item.ID, Content: codexMCPResultText(ev.Item)},
		}
	case "agent_message":
		if ev.Item.Text == "" {
			return nil
		}
		return []llm.Message{{Role: "assistant", Content: ev.Item.Text}}
	}
	return nil
}
