// OpenAI Responses API translation.
//
// Codex speaks the OpenAI Responses API: POST /v1/responses with instructions,
// input items, function tools, and max_output_tokens. Mayfly's one upstream is
// an OpenAI-compatible chat-completions endpoint. This file turns one
// Responses request into one chat-completions request and the chat answer back
// into a Responses object, so Codex reaches the model through the same broker
// and the same per-session budget as the built-in loop.
//
// Only the parts a coding harness uses are translated. A field this build does
// not model is dropped, because the upstream would reject it.
package broker

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ServeResponses handles POST /internal/v1/responses and POST /v1/responses: the
// OpenAI Responses API a harness such as Codex speaks.
//
// Streaming is served by buffering the upstream answer and replaying it as
// Responses server-sent events. The capture is bounded, and a larger answer is
// a clear error instead of a truncated transcript.
func (b *Broker) ServeResponses(w http.ResponseWriter, r *http.Request, sessionModel string, admit func(reqBytes int64, maxOut int64) error) CallResult {
	var res CallResult
	if r.Method != http.MethodPost {
		res.Status = http.StatusMethodNotAllowed
		res.RespBytes = writeResponsesError(w, res.Status, "method not allowed")
		return res
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, b.cfg.MaxBodyBytes+1))
	if err != nil {
		res.Status = http.StatusBadRequest
		res.RespBytes = writeResponsesError(w, res.Status, "read request body")
		return res
	}
	if int64(len(body)) > b.cfg.MaxBodyBytes {
		res.Status = http.StatusRequestEntityTooLarge
		res.RespBytes = writeResponsesError(w, res.Status, "request body too large")
		return res
	}
	translated, stream, err := responsesToOpenAI(body)
	if err != nil {
		res.Status = http.StatusBadRequest
		res.RespBytes = writeResponsesError(w, res.Status, err.Error())
		return res
	}
	// The upstream call is never streamed: the answer is translated as one
	// body and the harness stream is built from it. The model is the session's,
	// whatever the harness named.
	translated.Model = sessionModel
	translated.Stream = false
	upstreamBody, err := json.Marshal(translated)
	if err != nil {
		res.Status = http.StatusInternalServerError
		res.RespBytes = writeResponsesError(w, res.Status, "encode upstream request")
		return res
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/internal/v1/llm/chat/completions", bytes.NewReader(upstreamBody))
	if err != nil {
		res.Status = http.StatusInternalServerError
		res.RespBytes = writeResponsesError(w, res.Status, "build upstream request")
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	capture := &captureWriter{header: http.Header{}}
	res = b.ServeLLM(capture, req, sessionModel, admit)
	// A refusal is not forwarded: the admit hook stopped it before any upstream
	// request. Its status and body describe the refusal, so translate them. A
	// forwarded call that failed did reach the provider.
	if !res.Forwarded || res.Status >= http.StatusBadRequest {
		// A refusal may carry Retry-After, which a harness reads before it
		// retries a busy session. It was written into the capture, so copy it.
		if values := capture.header.Values("Retry-After"); len(values) > 0 {
			w.Header()["Retry-After"] = values
		}
		res.RespBytes = writeResponsesError(w, res.Status, capture.message())
		return res
	}
	if capture.overflow {
		res.Status = http.StatusBadGateway
		res.RespBytes = writeResponsesError(w, res.Status, "upstream response is too large to translate")
		return res
	}
	response, err := openAIToResponses(capture.body.Bytes(), sessionModel)
	if err != nil {
		res.Status = http.StatusBadGateway
		res.RespBytes = writeResponsesError(w, res.Status, "upstream response is not a completion")
		return res
	}
	if stream {
		res.Streamed = true
		res.RespBytes = writeResponsesStream(w, response)
		return res
	}
	res.RespBytes = writeResponsesBody(w, response)
	return res
}

// responsesRequest is the subset of a Responses request this build reads.
type responsesRequest struct {
	Model           string          `json:"model"`
	Instructions    string          `json:"instructions"`
	Input           json.RawMessage `json:"input"`
	Tools           []responsesTool `json:"tools"`
	MaxOutputTokens int             `json:"max_output_tokens"`
	ToolChoice      json.RawMessage `json:"tool_choice"`
	Stream          bool            `json:"stream"`
}

// responsesTool is one tool declaration. Codex puts the function fields at the
// top level; some clients nest them under function, so both are read.
type responsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Function    *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// responsesInputItem is one input item. The type decides which fields matter.
type responsesInputItem struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	// function_call
	CallID    string `json:"call_id"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	// function_call_output
	Output json.RawMessage `json:"output"`
}

// responsesContentPart is one message content part. Only a data: image source
// is carried: a URL would make the control plane fetch an arbitrary address.
type responsesContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL string `json:"image_url"`
}

// responsesResponse is the Responses body this build writes.
type responsesResponse struct {
	ID        string                `json:"id"`
	Object    string                `json:"object"`
	CreatedAt int64                 `json:"created_at"`
	Status    string                `json:"status"`
	Model     string                `json:"model"`
	Output    []responsesOutputItem `json:"output"`
	Usage     responsesUsage        `json:"usage"`
}

// responsesOutputItem is one entry of the output array: a message or a
// function call.
type responsesOutputItem struct {
	Type      string              `json:"type"`
	ID        string              `json:"id,omitempty"`
	Status    string              `json:"status,omitempty"`
	Role      string              `json:"role,omitempty"`
	Content   []responsesTextPart `json:"content,omitempty"`
	CallID    string              `json:"call_id,omitempty"`
	Name      string              `json:"name,omitempty"`
	Arguments string              `json:"arguments,omitempty"`
}

// responsesTextPart is one output_text part of a message item.
type responsesTextPart struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
}

// responsesUsage is the token count a Responses response reports.
type responsesUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// responsesToOpenAI translates one Responses request into one chat-completions
// request. The model is left empty for the caller to fill from the session, so
// a harness cannot pick a model. The second return reports whether the harness
// asked for a stream.
func responsesToOpenAI(raw []byte) (openAIRequest, bool, error) {
	var req responsesRequest
	if err := decodeOne(raw, &req); err != nil {
		return openAIRequest{}, false, fmt.Errorf("decode Responses request: %w", err)
	}
	out := openAIRequest{MaxTokens: req.MaxOutputTokens}
	if strings.TrimSpace(req.Instructions) != "" {
		out.Messages = append(out.Messages, openAIMessage{Role: "system", Content: mustJSON(req.Instructions)})
	}
	messages, err := responsesInputMessages(req.Input)
	if err != nil {
		return openAIRequest{}, false, fmt.Errorf("decode Responses input: %w", err)
	}
	out.Messages = append(out.Messages, messages...)
	if len(out.Messages) == 0 {
		return openAIRequest{}, false, errors.New("responses request has no input")
	}
	for _, tool := range req.Tools {
		name, description, parameters := tool.name(), tool.description(), tool.parametersJSON()
		if tool.Type != "" && tool.Type != "function" {
			continue
		}
		if name == "" {
			continue
		}
		out.Tools = append(out.Tools, openAITool{
			Type: "function",
			Function: openAIFunction{
				Name:        name,
				Description: description,
				Parameters:  parameters,
			},
		})
	}
	if len(out.Tools) > 0 {
		out.ToolChoice = responsesToolChoice(req.ToolChoice, out.Tools)
	}
	return out, req.Stream, nil
}

// name returns the tool name from the top level or the nested function object.
func (t responsesTool) name() string {
	if t.Name != "" {
		return t.Name
	}
	if t.Function != nil {
		return t.Function.Name
	}
	return ""
}

// description returns the tool description from either shape.
func (t responsesTool) description() string {
	if t.Description != "" {
		return t.Description
	}
	if t.Function != nil {
		return t.Function.Description
	}
	return ""
}

// parametersJSON returns the tool schema, defaulting to an empty object schema.
func (t responsesTool) parametersJSON() json.RawMessage {
	params := t.Parameters
	if len(params) == 0 && t.Function != nil {
		params = t.Function.Parameters
	}
	if len(bytes.TrimSpace(params)) == 0 || string(params) == "null" {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return params
}

// responsesInputMessages translates the input value, either one string or a
// list of message, function call, and function result items, in order.
func responsesInputMessages(raw json.RawMessage) ([]openAIMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, err
		}
		return []openAIMessage{{Role: "user", Content: mustJSON(text)}}, nil
	}
	var items []responsesInputItem
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	var out []openAIMessage
	for _, item := range items {
		switch item.Type {
		case "message", "":
			msg, err := responsesMessage(item)
			if err != nil {
				return nil, err
			}
			out = append(out, msg)
		case "function_call":
			callID := firstNonEmptyString(item.CallID, item.ID)
			args := item.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			out = append(out, openAIMessage{
				Role: "assistant",
				ToolCalls: []openAIToolCall{{
					ID:       callID,
					Type:     "function",
					Function: openAIFunctionCall{Name: item.Name, Arguments: args},
				}},
			})
		case "function_call_output":
			out = append(out, openAIMessage{
				Role:       "tool",
				ToolCallID: item.CallID,
				Content:    mustJSON(responsesOutputText(item.Output)),
			})
		}
		// A reasoning item is the model's private trace, and a type this build
		// does not know is dropped: the upstream would reject either.
	}
	return out, nil
}

// responsesMessage translates one message item into a chat message.
func responsesMessage(item responsesInputItem) (openAIMessage, error) {
	role := item.Role
	switch role {
	case "developer":
		role = "system"
	case "user", "assistant", "system":
	case "":
		role = "user"
	default:
		role = "user"
	}
	parts, text, err := responsesContent(item.Content)
	if err != nil {
		return openAIMessage{}, err
	}
	if len(parts) == 0 {
		return openAIMessage{Role: role, Content: mustJSON(text)}, nil
	}
	all := make([]json.RawMessage, 0, len(parts)+1)
	if text != "" {
		all = append(all, mustJSON(map[string]string{"type": "text", "text": text}))
	}
	all = append(all, parts...)
	content, err := json.Marshal(all)
	if err != nil {
		return openAIMessage{}, err
	}
	return openAIMessage{Role: role, Content: content}, nil
}

// responsesContent decodes a message content value, which is a string or a part
// list. Image parts keep only a data: source, so a remote URL is never fetched.
func responsesContent(raw json.RawMessage) ([]json.RawMessage, string, error) {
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
	var parts []responsesContentPart
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return nil, "", err
	}
	var images []json.RawMessage
	var texts []string
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		case "input_image":
			if strings.HasPrefix(p.ImageURL, "data:") {
				images = append(images, mustJSON(map[string]any{
					"type":      "image_url",
					"image_url": map[string]string{"url": p.ImageURL},
				}))
			}
		}
	}
	return images, joinText(texts), nil
}

// responsesOutputText flattens a function result value, which is a string or a
// part list, into the text the model reads.
func responsesOutputText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err == nil {
			return text
		}
		return string(trimmed)
	}
	_, text, err := responsesContent(trimmed)
	if err != nil {
		return string(trimmed)
	}
	return text
}

// responsesToolChoice maps a Responses tool choice onto the chat form. A forced
// choice that names an undeclared tool is dropped, because the upstream
// rejects it.
func responsesToolChoice(raw json.RawMessage, tools []openAITool) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	// "auto", "none", and "required" are strings in both APIs.
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		switch asString {
		case "auto", "none", "required":
			return mustJSON(asString)
		}
		return nil
	}
	var choice struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &choice); err != nil || choice.Type != "function" {
		return nil
	}
	if choice.Name == "" || !declaresOpenAITool(tools, choice.Name) {
		return nil
	}
	return mustJSON(map[string]any{
		"type":     "function",
		"function": map[string]string{"name": choice.Name},
	})
}

// declaresOpenAITool reports whether tools contains a function named name.
func declaresOpenAITool(tools []openAITool, name string) bool {
	for _, t := range tools {
		if t.Function.Name == name {
			return true
		}
	}
	return false
}

// firstNonEmptyString returns the first value that is not empty.
func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// openAIToResponses translates one chat-completions response into a Responses
// object. model names the model the session was assigned, not what the
// upstream echoed.
func openAIToResponses(raw []byte, model string) (responsesResponse, error) {
	var resp openAIResponse
	if err := decodeOne(raw, &resp); err != nil {
		return responsesResponse{}, fmt.Errorf("decode completion: %w", err)
	}
	if len(resp.Choices) == 0 {
		return responsesResponse{}, errNoChoice
	}
	choice := resp.Choices[0]
	out := responsesResponse{
		ID:        responsesID(resp.ID),
		Object:    "response",
		CreatedAt: timeNowUnix(),
		Status:    "completed",
		Model:     model,
		Usage: responsesUsage{
			InputTokens:  resp.Usage.PromptTokens,
			OutputTokens: resp.Usage.CompletionTokens,
			TotalTokens:  resp.Usage.PromptTokens + resp.Usage.CompletionTokens,
		},
	}
	if text := contentText(choice.Message.Content); text != "" {
		out.Output = append(out.Output, messageItem(text))
	}
	for i, call := range choice.Message.ToolCalls {
		callID := call.ID
		if callID == "" {
			callID = fmt.Sprintf("call_%d", i)
		}
		args := call.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		out.Output = append(out.Output, responsesOutputItem{
			Type:      "function_call",
			ID:        "fc_" + callID,
			Status:    "completed",
			CallID:    callID,
			Name:      call.Function.Name,
			Arguments: args,
		})
	}
	if len(out.Output) == 0 {
		// A Responses object carries at least one output item.
		out.Output = append(out.Output, messageItem(""))
	}
	return out, nil
}

// messageItem builds one assistant message output item.
func messageItem(text string) responsesOutputItem {
	return responsesOutputItem{
		Type:    "message",
		ID:      "msg_" + randomHex(12),
		Status:  "completed",
		Role:    "assistant",
		Content: []responsesTextPart{{Type: "output_text", Text: text, Annotations: []any{}}},
	}
}

// responsesID turns an upstream completion id into a Responses id. The upstream
// id may be empty, so a generated suffix keeps every response identifiable.
func responsesID(upstream string) string {
	if upstream == "" {
		return "resp_" + randomHex(12)
	}
	return "resp_" + upstream
}

// randomHex returns n random bytes as hex, or zeros when the source fails.
func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(buf)
}

// timeNowUnix is the creation time of a response, in whole seconds.
var timeNowUnix = func() int64 { return time.Now().Unix() }

// writeResponsesBody writes one Responses body and returns its size.
func writeResponsesBody(w http.ResponseWriter, response responsesResponse) int64 {
	payload, err := json.Marshal(response)
	if err != nil {
		return writeResponsesError(w, http.StatusInternalServerError, "encode response")
	}
	payload = append(payload, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	n, _ := w.Write(payload)
	return int64(n)
}

// writeResponsesError writes the OpenAI error envelope a Responses client
// reads: {"error":{"message":...,"type":...,"code":...}}.
func writeResponsesError(w http.ResponseWriter, status int, message string) int64 {
	kind := "server_error"
	switch status {
	case http.StatusBadRequest:
		kind = "invalid_request_error"
	case http.StatusUnauthorized:
		kind = "authentication_error"
	case http.StatusForbidden:
		kind = "permission_error"
	case http.StatusNotFound:
		kind = "not_found_error"
	case http.StatusRequestEntityTooLarge:
		kind = "invalid_request_error"
	case http.StatusTooManyRequests:
		kind = "rate_limit_error"
	}
	envelope := map[string]any{"error": map[string]any{
		"message": message,
		"type":    kind,
		"code":    nil,
	}}
	if status == http.StatusTooManyRequests {
		envelope["error"].(map[string]any)["code"] = "rate_limit_exceeded"
	}
	payload, err := json.Marshal(envelope)
	if err != nil {
		payload = []byte(`{"error":{"message":"internal error","type":"server_error","code":null}}`)
	}
	payload = append(payload, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	n, _ := w.Write(payload)
	return int64(n)
}

// writeResponsesStream replays one translated response as the server-sent event
// sequence a Responses client expects. The sequence adds an item and its
// content parts, sends the text or the call arguments as one delta, closes each
// item, and finishes with response.completed.
func writeResponsesStream(w http.ResponseWriter, response responsesResponse) int64 {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	var written int64
	emit := func(event string, value any) {
		payload, err := json.Marshal(value)
		if err != nil {
			return
		}
		n, _ := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, payload)
		written += int64(n)
		if flusher != nil {
			flusher.Flush()
		}
	}
	inProgress := response
	inProgress.Status = "in_progress"
	inProgress.Output = nil
	emit("response.created", map[string]any{
		"type":     "response.created",
		"response": inProgress,
	})
	for i, item := range response.Output {
		emit("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": i,
			"item":         item,
		})
		switch item.Type {
		case "function_call":
			emit("response.function_call_arguments.delta", map[string]any{
				"type":         "response.function_call_arguments.delta",
				"item_id":      item.ID,
				"output_index": i,
				"delta":        item.Arguments,
			})
			emit("response.function_call_arguments.done", map[string]any{
				"type":         "response.function_call_arguments.done",
				"item_id":      item.ID,
				"output_index": i,
				"arguments":    item.Arguments,
			})
		default:
			part := item.Content[0]
			emit("response.content_part.added", map[string]any{
				"type":          "response.content_part.added",
				"item_id":       item.ID,
				"output_index":  i,
				"content_index": 0,
				"part":          responsesTextPart{Type: "output_text", Text: "", Annotations: []any{}},
			})
			if part.Text != "" {
				emit("response.output_text.delta", map[string]any{
					"type":          "response.output_text.delta",
					"item_id":       item.ID,
					"output_index":  i,
					"content_index": 0,
					"delta":         part.Text,
				})
			}
			emit("response.output_text.done", map[string]any{
				"type":          "response.output_text.done",
				"item_id":       item.ID,
				"output_index":  i,
				"content_index": 0,
				"text":          part.Text,
			})
			emit("response.content_part.done", map[string]any{
				"type":          "response.content_part.done",
				"item_id":       item.ID,
				"output_index":  i,
				"content_index": 0,
				"part":          part,
			})
		}
		emit("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": i,
			"item":         item,
		})
	}
	emit("response.completed", map[string]any{
		"type":     "response.completed",
		"response": response,
	})
	return written
}
