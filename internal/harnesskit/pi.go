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

// piEvent is one line of Pi's `--mode json` event stream. The stream is
// session-level: a header, then agent, turn, message, tool, and retry events.
// Only the records that carry model-visible content are translated.
type piEvent struct {
	Type string `json:"type"`
	// Message is the authoritative completed message on message_end.
	Message *piMessage `json:"message"`
	// Messages is the run's generated messages on agent_end.
	Messages []piMessage `json:"messages"`
	// Tool execution lifecycle.
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	Result     json.RawMessage `json:"result"`
	IsError    bool            `json:"isError"`
	// Retry and error records.
	Success      *bool  `json:"success"`
	FinalError   string `json:"finalError"`
	ErrorMessage string `json:"errorMessage"`
	Error        string `json:"error"`
}

// piMessage is one entry of Pi's message union: a user message, an assistant
// message, or a tool result. Content is a string for a user message and a block
// list for the other roles, so it stays raw until the role decides its shape.
type piMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
	ToolCallID   string          `json:"toolCallId"`
	ToolName     string          `json:"toolName"`
	IsError      bool            `json:"isError"`
}

// piContentBlock is one content block of an assistant message. A tool call is
// the model's request; Pi executes it afterwards and reports the execution as a
// separate tool_execution_start record.
type piContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// PiStream translates Pi's JSONL stream into Mayfly thread events and the
// model-visible messages the bundle carries. Pi reports the same tool call twice
// (once in the assistant message, once when execution starts) and the same
// result twice (once when execution ends, once in the tool result message), so
// the translator tracks seen call IDs and emits each side exactly once. It is
// not safe for concurrent use; one stream reader owns one PiStream.
type PiStream struct {
	logger    *slog.Logger
	announced map[string]struct{}
	completed map[string]struct{}
	lastError string
}

// NewPiStream returns a translator. A nil logger discards malformed lines.
func NewPiStream(logger *slog.Logger) *PiStream {
	return &PiStream{
		logger:    logger,
		announced: make(map[string]struct{}),
		completed: make(map[string]struct{}),
	}
}

// Translate turns one line into zero or more events and the model-visible
// messages it stands for. An unknown type, a stream header, and a malformed
// line produce nothing.
func (s *PiStream) Translate(line []byte) ([]model.Event, []llm.Message) {
	var ev piEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		if s.logger != nil {
			s.logger.Warn("pi stream line is not JSON", "error", err)
		}
		return nil, nil
	}
	switch ev.Type {
	case "message_end":
		return s.messageEnd(ev.Message)
	case "tool_execution_start":
		return s.toolStart(ev)
	case "tool_execution_end":
		return s.toolEnd(ev)
	case "agent_end":
		if text := piRunError(ev.Messages); text != "" {
			return s.errorEvent(text)
		}
	case "auto_retry_end":
		if ev.Success != nil && !*ev.Success {
			return s.errorEvent(firstNonEmpty(ev.FinalError, "model call failed"))
		}
	case "error":
		return s.errorEvent(firstNonEmpty(ev.Error, ev.ErrorMessage, "model call failed"))
	}
	return nil, nil
}

// messageEnd translates a completed message. An assistant message carries the
// final text and the tool calls the model asked for. A toolResult message
// carries a tool's outcome and is skipped when tool_execution_end already
// reported that call.
func (s *PiStream) messageEnd(msg *piMessage) ([]model.Event, []llm.Message) {
	if msg == nil {
		return nil, nil
	}
	switch msg.Role {
	case "assistant":
		var events []model.Event
		var messages []llm.Message
		finish := piFinishReason(msg.StopReason)
		for _, block := range piBlocks(msg.Content) {
			switch block.Type {
			case "text":
				if block.Text == "" {
					continue
				}
				events = append(events, model.Event{
					Type:  model.EventAssistantMessage,
					Actor: "agent",
					Text:  block.Text,
					Data:  model.AssistantMessageData{FinishReason: finish},
				})
				messages = append(messages, llm.Message{Role: "assistant", Content: block.Text})
			case "toolCall":
				args := rawOrObject(block.Arguments)
				if !s.announce(block.ID) {
					continue
				}
				events = append(events, model.Event{
					Type:  model.EventToolCall,
					Actor: "agent",
					Data:  model.ToolCallData{Tool: block.Name, CallID: block.ID, Arguments: args},
				})
				messages = append(messages, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
					ID:       block.ID,
					Type:     "function",
					Function: llm.FunctionCall{Name: block.Name, Arguments: args},
				}}})
			}
		}
		return events, messages
	case "toolResult":
		if !s.complete(msg.ToolCallID) {
			return nil, nil
		}
		text := toolResultContent(msg.Content)
		return []model.Event{{
				Type:  model.EventToolResult,
				Actor: "agent",
				Text:  text,
				Data:  model.ToolResultData{Tool: msg.ToolName, CallID: msg.ToolCallID, Error: msg.IsError},
			}},
			[]llm.Message{{Role: "tool", ToolCallID: msg.ToolCallID, Content: text}}
	}
	// A user message and any extension message are not model turns this
	// adapter records: the adapter writes the session prompt itself.
	return nil, nil
}

// toolStart translates a tool execution start. The assistant message that
// requested the call normally arrives first and already produced the tool_call
// event, so a known call ID is skipped. A call with no assistant message (an
// extension or a resumed run) is still reported.
func (s *PiStream) toolStart(ev piEvent) ([]model.Event, []llm.Message) {
	if !s.announce(ev.ToolCallID) {
		return nil, nil
	}
	return []model.Event{{
		Type:  model.EventToolCall,
		Actor: "agent",
		Data:  model.ToolCallData{Tool: ev.ToolName, CallID: ev.ToolCallID, Arguments: rawOrObject(ev.Args)},
	}}, nil
}

// toolEnd translates a completed tool execution. Pi then sends the matching
// toolResult message, which complete suppresses.
func (s *PiStream) toolEnd(ev piEvent) ([]model.Event, []llm.Message) {
	if !s.complete(ev.ToolCallID) {
		return nil, nil
	}
	text := piResultText(ev.Result)
	return []model.Event{{
			Type:  model.EventToolResult,
			Actor: "agent",
			Text:  text,
			Data:  model.ToolResultData{Tool: ev.ToolName, CallID: ev.ToolCallID, Error: ev.IsError},
		}},
		[]llm.Message{{Role: "tool", ToolCallID: ev.ToolCallID, Content: text}}
}

// errorEvent reports one failure. Pi retries a retryable provider error, so the
// same message can arrive from the failed run and from the final retry report;
// the second copy adds nothing to the transcript and is dropped.
func (s *PiStream) errorEvent(text string) ([]model.Event, []llm.Message) {
	if text == s.lastError {
		return nil, nil
	}
	s.lastError = text
	return []model.Event{{Type: model.EventError, Actor: "agent", Text: text}}, nil
}

// announce records a tool call ID and reports whether it is new. An empty ID
// comes from a malformed record and is never deduplicated.
func (s *PiStream) announce(id string) bool {
	if id == "" {
		return true
	}
	if _, ok := s.announced[id]; ok {
		return false
	}
	s.announced[id] = struct{}{}
	return true
}

// complete records a finished tool call ID and reports whether it is new.
func (s *PiStream) complete(id string) bool {
	if id == "" {
		return true
	}
	if _, ok := s.completed[id]; ok {
		return false
	}
	s.completed[id] = struct{}{}
	return true
}

// piRunError returns the failure an agent run ended with. Pi emits one
// agent_end per low-level run, and a failed turn is marked on the last
// assistant message.
func piRunError(msgs []piMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]
		if msg.Role != "assistant" {
			continue
		}
		if msg.StopReason != "error" {
			return ""
		}
		return firstNonEmpty(msg.ErrorMessage, "assistant turn failed")
	}
	return ""
}

// piFinishReason maps Pi's stop reason onto the finish reason the thread
// records. Pi names a tool request "toolUse"; the OpenAI shape the built-in loop
// records calls the same state "tool_calls".
func piFinishReason(stop string) string {
	switch stop {
	case "":
		return "stop"
	case "toolUse":
		return "tool_calls"
	default:
		return stop
	}
}

// piBlocks decodes message content into blocks. Content is a plain string for a
// user message, so a failed decode yields no blocks.
func piBlocks(raw json.RawMessage) []piContentBlock {
	var blocks []piContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	return blocks
}

// piResultText flattens a tool execution result. Pi wraps the tool's content
// blocks in a result object with a details field, so the text comes from its
// content member; a bare content value is read directly.
func piResultText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var wrapper struct {
		Content json.RawMessage `json:"content"`
	}
	if trimmed[0] == '{' && json.Unmarshal(raw, &wrapper) == nil && len(wrapper.Content) > 0 {
		return toolResultContent(wrapper.Content)
	}
	return toolResultContent(raw)
}

// rawOrObject returns a JSON arguments value, defaulting to an empty object.
func rawOrObject(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	return trimmed
}

// ReadPiEvents translates Pi's `--mode json` stream into Mayfly thread events.
// It posts each event, mirrors it to the local log, and records the
// model-visible message when conv is non-nil so the bundle carries the
// conversation the transcript reads.
func ReadPiEvents(ctx context.Context, r io.Reader, client *platformclient.Client, events *EventLog, conv *ConversationLog, logger *slog.Logger) {
	stream := NewPiStream(logger)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		translated, msgs := stream.Translate(line)
		if conv != nil {
			for _, msg := range msgs {
				if err := conv.Append(msg); err != nil {
					logger.Warn("record conversation", "error", err)
				}
			}
		}
		for _, ev := range translated {
			ev.Time = time.Now().UTC()
			if err := client.Emit(ctx, ev); err != nil {
				logger.Warn("post event", "type", ev.Type, "error", err)
			}
			_ = events.Write(ev)
		}
	}
	if err := sc.Err(); err != nil {
		logger.Warn("read pi stream", "error", err)
	}
}
