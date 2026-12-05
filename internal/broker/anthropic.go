// Anthropic Messages API translation.
//
// A third-party harness such as Claude Code speaks the Anthropic Messages API:
// POST /v1/messages with system, messages, tools, and max_tokens. Mayfly's one
// upstream is an OpenAI-compatible endpoint. This file turns one Anthropic
// request into one OpenAI chat-completions request and the OpenAI response
// back into an Anthropic message, so a harness reaches the model through the
// same broker and the same per-session budget as the built-in loop.
//
// Only the parts a coding harness uses are translated: text, tool calls, tool
// results, and images. A field the harness sends that this build does not model
// is dropped rather than passed through, because the upstream would reject it.
package broker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// anthropicRequest is the subset of an Anthropic Messages request this build
// reads. Decoding into named fields lets an unknown field be dropped.
type anthropicRequest struct {
	Model      string             `json:"model"`
	System     json.RawMessage    `json:"system"`
	Messages   []anthropicMessage `json:"messages"`
	Tools      []anthropicTool    `json:"tools"`
	MaxTokens  int                `json:"max_tokens"`
	Stream     bool               `json:"stream"`
	ToolChoice json.RawMessage    `json:"tool_choice"`
}

// anthropicMessage is one conversation message. Content is either a string or
// a list of blocks.
type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// anthropicBlock is one content block. The type decides which fields matter.
type anthropicBlock struct {
	Type string `json:"type"`
	// text
	Text string `json:"text,omitempty"`
	// image
	Source *anthropicImageSource `json:"source,omitempty"`
	// tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// tool_result
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

// anthropicImageSource is an image block's source. Only base64 is carried: a
// URL source would make the control plane fetch an arbitrary address.
type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
}

// anthropicTool is one tool declaration.
type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// anthropicResponse is the Anthropic message body this build writes.
type anthropicResponse struct {
	ID           string           `json:"id"`
	Type         string           `json:"type"`
	Role         string           `json:"role"`
	Model        string           `json:"model"`
	Content      []anthropicBlock `json:"content"`
	StopReason   string           `json:"stop_reason"`
	StopSequence *string          `json:"stop_sequence"`
	Usage        anthropicUsage   `json:"usage"`
}

// anthropicUsage is the token counts an Anthropic response reports.
type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// openAIRequest is the chat-completions body the broker forwards.
type openAIRequest struct {
	Model      string          `json:"model"`
	Messages   []openAIMessage `json:"messages"`
	Tools      []openAITool    `json:"tools,omitempty"`
	MaxTokens  int             `json:"max_tokens,omitempty"`
	Stream     bool            `json:"stream,omitempty"`
	ToolChoice json.RawMessage `json:"tool_choice,omitempty"`
}

// openAIMessage is one chat-completions message. Content is a string or a list
// of parts.
type openAIMessage struct {
	Role       string           `json:"role"`
	Content    json.RawMessage  `json:"content,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

// openAIToolCall is one call the model requested.
type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIFunctionCall `json:"function"`
}

// openAIFunctionCall carries a tool name and its JSON arguments.
type openAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// openAITool is one tool declaration.
type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

// openAIFunction is the schema of one tool.
type openAIFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// openAIResponse is the non-streamed chat-completions body this build reads
// back from the upstream.
type openAIResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Role      string           `json:"role"`
			Content   json.RawMessage  `json:"content"`
			ToolCalls []openAIToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// errNoChoice reports an upstream body with no choice to translate.
var errNoChoice = errors.New("upstream response has no choice")

// anthropicToOpenAI translates one Anthropic Messages request into one
// chat-completions request. The model is left empty for the caller to fill
// from the session, so a harness cannot pick a model.
func anthropicToOpenAI(raw []byte) (openAIRequest, error) {
	var req anthropicRequest
	if err := decodeOne(raw, &req); err != nil {
		return openAIRequest{}, fmt.Errorf("decode Anthropic request: %w", err)
	}
	if len(req.Messages) == 0 {
		return openAIRequest{}, errors.New("anthropic request has no messages")
	}
	out := openAIRequest{
		MaxTokens: req.MaxTokens,
		Stream:    req.Stream,
	}
	if choice := translateToolChoice(req.ToolChoice, req.Tools); len(choice) > 0 {
		out.ToolChoice = choice
	}

	// Anthropic carries the system prompt as text or as blocks. The system
	// prompt is one chat message here, so blocks are joined in order.
	if system := systemText(req.System); system != "" {
		out.Messages = append(out.Messages, openAIMessage{
			Role:    "system",
			Content: mustJSON(system),
		})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "user":
			out.Messages = append(out.Messages, translateUser(m.Content)...)
		case "assistant":
			msg, err := translateAssistant(m.Content)
			if err != nil {
				return openAIRequest{}, err
			}
			out.Messages = append(out.Messages, msg)
		default:
			return openAIRequest{}, fmt.Errorf("unsupported Anthropic role %q", m.Role)
		}
	}
	for _, t := range req.Tools {
		if t.Name == "" {
			continue
		}
		params := t.InputSchema
		if len(params) == 0 || string(params) == "null" {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, openAITool{
			Type: "function",
			Function: openAIFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			},
		})
	}
	return out, nil
}

// anthropicBlocks decodes a content value that is either a string or a block
// list, in order.
func anthropicBlocks(raw json.RawMessage) ([]anthropicBlock, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, "", nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, "", err
		}
		return nil, text, nil
	}
	var blocks []anthropicBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil, "", err
	}
	return blocks, "", nil
}

// translateUser turns one user message into the chat messages it stands for. A
// tool result is a separate chat message that names the call it answers, so one
// Anthropic user turn can become several.
func translateUser(raw json.RawMessage) []openAIMessage {
	blocks, text, err := anthropicBlocks(raw)
	if err != nil {
		// A body this shape-check could not read is forwarded as text so the
		// upstream can report it, rather than failing inside the control plane.
		return []openAIMessage{{Role: "user", Content: mustJSON(string(raw))}}
	}
	if blocks == nil {
		return []openAIMessage{{Role: "user", Content: mustJSON(text)}}
	}
	var out []openAIMessage
	var parts []json.RawMessage
	var texts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				texts = append(texts, b.Text)
			}
		case "image":
			if part, ok := imagePart(b.Source); ok {
				parts = append(parts, part)
			}
		case "tool_result":
			// Flush the text gathered so far before the tool message, so the
			// order the harness sent survives.
			if len(texts) > 0 || len(parts) > 0 {
				out = append(out, userMessage(texts, parts))
				texts, parts = nil, nil
			}
			out = append(out, openAIMessage{
				Role:       "tool",
				ToolCallID: b.ToolUseID,
				Content:    mustJSON(toolResultText(b.Content)),
			})
		}
	}
	if len(texts) > 0 || len(parts) > 0 {
		out = append(out, userMessage(texts, parts))
	}
	if len(out) == 0 {
		// An empty turn still needs a body, or the upstream rejects the request.
		out = append(out, userMessage(nil, nil))
	}
	return out
}

// userMessage builds one user message from text and image parts. Text only
// stays a plain string so a text-only upstream sees the simple shape.
func userMessage(texts []string, parts []json.RawMessage) openAIMessage {
	if len(parts) == 0 {
		return openAIMessage{Role: "user", Content: mustJSON(joinText(texts))}
	}
	all := make([]json.RawMessage, 0, len(parts)+1)
	for _, t := range texts {
		all = append(all, mustJSON(map[string]string{"type": "text", "text": t}))
	}
	all = append(all, parts...)
	content, _ := json.Marshal(all)
	return openAIMessage{Role: "user", Content: content}
}

// imagePart turns an Anthropic image source into an OpenAI image part. A
// URL source is dropped: fetching it would let a harness make the control plane
// dial an arbitrary address.
func imagePart(src *anthropicImageSource) (json.RawMessage, bool) {
	if src == nil || src.Type != "base64" || src.Data == "" {
		return nil, false
	}
	mime := src.MediaType
	if mime == "" {
		mime = "image/png"
	}
	return mustJSON(map[string]any{
		"type": "image_url",
		"image_url": map[string]string{
			"url": "data:" + mime + ";base64," + src.Data,
		},
	}), true
}

// toolResultText flattens a tool_result content value, which is text or a block
// list, into the text the model reads.
func toolResultText(raw json.RawMessage) string {
	blocks, text, err := anthropicBlocks(raw)
	if err != nil {
		return string(raw)
	}
	if blocks == nil {
		return text
	}
	var out []string
	for _, b := range blocks {
		if b.Type == "text" {
			out = append(out, b.Text)
		}
	}
	return joinText(out)
}

// translateAssistant turns one assistant message into a chat message with its
// requested tool calls.
func translateAssistant(raw json.RawMessage) (openAIMessage, error) {
	blocks, text, err := anthropicBlocks(raw)
	if err != nil {
		return openAIMessage{}, fmt.Errorf("decode assistant content: %w", err)
	}
	if blocks == nil {
		return openAIMessage{Role: "assistant", Content: mustJSON(text)}, nil
	}
	var texts []string
	var calls []openAIToolCall
	for _, b := range blocks {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "tool_use":
			args := "{}"
			if len(b.Input) > 0 && string(b.Input) != "null" {
				args = string(b.Input)
			}
			calls = append(calls, openAIToolCall{
				ID:       b.ID,
				Type:     "function",
				Function: openAIFunctionCall{Name: b.Name, Arguments: args},
			})
		}
	}
	msg := openAIMessage{Role: "assistant", ToolCalls: calls}
	if joined := joinText(texts); joined != "" || len(calls) == 0 {
		msg.Content = mustJSON(joined)
	}
	return msg, nil
}

// systemText joins a system prompt that is text or a block list.
func systemText(raw json.RawMessage) string {
	blocks, text, err := anthropicBlocks(raw)
	if err != nil {
		return ""
	}
	if blocks == nil {
		return text
	}
	var out []string
	for _, b := range blocks {
		if b.Type == "text" {
			out = append(out, b.Text)
		}
	}
	return joinText(out)
}

// translateToolChoice maps an Anthropic tool_choice onto the chat form. A choice
// that names a tool needs that tool declared, and Anthropic sends a different
// shape for it, so an unknown shape is dropped.
func translateToolChoice(raw json.RawMessage, tools []anthropicTool) json.RawMessage {
	if len(tools) == 0 || len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var choice struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &choice); err != nil {
		return nil
	}
	switch choice.Type {
	case "auto":
		return mustJSON("auto")
	case "any":
		return mustJSON("required")
	case "none":
		return mustJSON("none")
	case "tool":
		// A forced choice names one tool. The chat form nests that name under
		// function, and the upstream rejects a name that is not declared, so
		// an undeclared name is dropped.
		if choice.Name == "" || !declaresTool(tools, choice.Name) {
			return nil
		}
		return mustJSON(map[string]any{
			"type":     "function",
			"function": map[string]string{"name": choice.Name},
		})
	}
	return nil
}

// declaresTool reports whether tools contains a tool named name.
func declaresTool(tools []anthropicTool, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// openAIToAnthropic translates one chat-completions response into an Anthropic
// message. model names the model the session was assigned, not what the
// upstream echoed.
func openAIToAnthropic(raw []byte, model string) (anthropicResponse, error) {
	var resp openAIResponse
	if err := decodeOne(raw, &resp); err != nil {
		return anthropicResponse{}, fmt.Errorf("decode completion: %w", err)
	}
	if len(resp.Choices) == 0 {
		return anthropicResponse{}, errNoChoice
	}
	choice := resp.Choices[0]
	out := anthropicResponse{
		ID:    "msg_" + resp.ID,
		Type:  "message",
		Role:  "assistant",
		Model: model,
		Usage: anthropicUsage{
			InputTokens:  resp.Usage.PromptTokens,
			OutputTokens: resp.Usage.CompletionTokens,
		},
	}
	if text := contentText(choice.Message.Content); text != "" {
		out.Content = append(out.Content, anthropicBlock{Type: "text", Text: text})
	}
	for _, call := range choice.Message.ToolCalls {
		input := json.RawMessage(call.Function.Arguments)
		if len(bytes.TrimSpace(input)) == 0 || !json.Valid(input) {
			input = json.RawMessage(`{}`)
		}
		out.Content = append(out.Content, anthropicBlock{
			Type:  "tool_use",
			ID:    call.ID,
			Name:  call.Function.Name,
			Input: input,
		})
	}
	if len(out.Content) == 0 {
		// An Anthropic message carries at least one block.
		out.Content = []anthropicBlock{{Type: "text", Text: ""}}
	}
	out.StopReason = anthropicStopReason(choice.FinishReason, len(choice.Message.ToolCalls) > 0)
	return out, nil
}

// anthropicStopReason maps a chat finish reason. A requested tool call is the
// harness's cue to run it, so it sets tool_use whatever the reason says.
func anthropicStopReason(finish string, hasTools bool) string {
	if hasTools {
		return "tool_use"
	}
	switch finish {
	case "length":
		return "max_tokens"
	case "stop", "":
		return "end_turn"
	}
	return "end_turn"
}

// contentText reads a chat message content value that is a string or a part
// list, keeping the text parts.
func contentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return ""
		}
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return ""
	}
	var out []string
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			out = append(out, p.Text)
		}
	}
	return joinText(out)
}

// joinText joins non-empty strings with a newline, so a text part keeps the
// separation the harness sent.
func joinText(parts []string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return ""
	}
	b := []byte(out[0])
	for _, p := range out[1:] {
		b = append(b, '\n')
		b = append(b, p...)
	}
	return string(b)
}

// mustJSON encodes a value this file already knows is encodable, such as a
// string or a fixed map. A value that fails is an empty JSON string.
func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return raw
}

// decodeOne decodes exactly one JSON value and rejects trailing data.
func decodeOne(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after JSON value")
	}
	return nil
}
