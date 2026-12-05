package broker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ServeMessages handles POST /internal/v1/messages and POST /v1/messages: the
// Anthropic Messages API a third-party harness such as Claude Code speaks. It
// translates the request to the one OpenAI-compatible upstream, calls the same
// proxy path as ServeLLM, and translates the answer back.
//
// Streaming is served by buffering the upstream answer and replaying it as
// Anthropic server-sent events. A harness reads the same event sequence it
// expects, while the control plane keeps the usage report and the budget charge
// of a non-streamed call. The capture is bounded; a larger answer is a clear
// error instead of a truncated transcript.
func (b *Broker) ServeMessages(w http.ResponseWriter, r *http.Request, sessionModel string, admit func(reqBytes int64, maxOut int64) error) CallResult {
	var res CallResult
	if r.Method != http.MethodPost {
		res.Status = http.StatusMethodNotAllowed
		res.RespBytes = writeAnthropicError(w, res.Status, "method not allowed")
		return res
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, b.cfg.MaxBodyBytes+1))
	if err != nil {
		res.Status = http.StatusBadRequest
		res.RespBytes = writeAnthropicError(w, res.Status, "read request body")
		return res
	}
	if int64(len(body)) > b.cfg.MaxBodyBytes {
		res.Status = http.StatusRequestEntityTooLarge
		res.RespBytes = writeAnthropicError(w, res.Status, "request body too large")
		return res
	}
	translated, err := anthropicToOpenAI(body)
	if err != nil {
		res.Status = http.StatusBadRequest
		res.RespBytes = writeAnthropicError(w, res.Status, err.Error())
		return res
	}
	stream := translated.Stream
	// The upstream call is never streamed: the answer is translated as one
	// body and the harness stream is built from it.
	translated.Model = sessionModel
	translated.Stream = false
	upstreamBody, err := json.Marshal(translated)
	if err != nil {
		res.Status = http.StatusInternalServerError
		res.RespBytes = writeAnthropicError(w, res.Status, "encode upstream request")
		return res
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/internal/v1/llm/chat/completions", bytes.NewReader(upstreamBody))
	if err != nil {
		res.Status = http.StatusInternalServerError
		res.RespBytes = writeAnthropicError(w, res.Status, "build upstream request")
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	capture := &captureWriter{header: http.Header{}}
	res = b.ServeLLM(capture, req, sessionModel, admit)
	// A refusal is not forwarded: the admit hook stopped it before any upstream
	// request. Its status and body already describe the refusal, so translate
	// them as-is. A forwarded call that failed did reach the provider.
	if !res.Forwarded || res.Status >= http.StatusBadRequest {
		// A refusal may carry Retry-After, which a harness reads to wait before
		// retrying a busy session. It was written into the capture, so copy it.
		if values := capture.header.Values("Retry-After"); len(values) > 0 {
			w.Header()["Retry-After"] = values
		}
		res.RespBytes = writeAnthropicError(w, res.Status, capture.message())
		return res
	}
	if capture.overflow {
		res.Status = http.StatusBadGateway
		res.RespBytes = writeAnthropicError(w, res.Status, "upstream response is too large to translate")
		return res
	}
	message, err := openAIToAnthropic(capture.body.Bytes(), sessionModel)
	if err != nil {
		res.Status = http.StatusBadGateway
		res.RespBytes = writeAnthropicError(w, res.Status, "upstream response is not a completion")
		return res
	}
	if stream {
		res.Streamed = true
		res.RespBytes = writeAnthropicStream(w, message)
		return res
	}
	res.RespBytes = writeAnthropicMessage(w, message)
	return res
}

// captureWriter records one proxied response so it can be translated. It keeps
// a bounded body and counts every byte.
type captureWriter struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	overflow bool
}

// maxTranslateBytes bounds the answer this proxy buffers before translating it.
const maxTranslateBytes = 8 << 20

func (c *captureWriter) Header() http.Header { return c.header }

func (c *captureWriter) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *captureWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	if !c.overflow {
		if c.body.Len()+len(p) > maxTranslateBytes {
			c.overflow = true
			c.body.Reset()
		} else {
			c.body.Write(p)
		}
	}
	return len(p), nil
}

// message reads the error text from a captured refusal or upstream error body.
// A refusal carries {"error":"...","code":"..."}; a provider error carries
// {"error":{"message":"...","type":"..."}}, the shape the rest of the control
// plane parses. An unrecognised body is passed through trimmed.
func (c *captureWriter) message() string {
	var envelope struct {
		Error  json.RawMessage `json:"error"`
		Detail string          `json:"message"`
	}
	if err := json.Unmarshal(c.body.Bytes(), &envelope); err != nil {
		if text := strings.TrimSpace(c.body.String()); text != "" {
			return text
		}
		return "model backend rejected the request"
	}
	// A refusal writes the error as a plain string.
	var asString string
	if err := json.Unmarshal(envelope.Error, &asString); err == nil && asString != "" {
		return asString
	}
	// A provider writes an object with a message and a type.
	var asObject struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(envelope.Error, &asObject); err == nil && asObject.Message != "" {
		return asObject.Message
	}
	if envelope.Detail != "" {
		return envelope.Detail
	}
	if text := strings.TrimSpace(string(envelope.Error)); text != "" && text != "null" {
		return text
	}
	return "model backend rejected the request"
}

// writeAnthropicMessage writes an Anthropic message body and returns its size.
func writeAnthropicMessage(w http.ResponseWriter, message anthropicResponse) int64 {
	payload, err := json.Marshal(message)
	if err != nil {
		return writeAnthropicError(w, http.StatusInternalServerError, "encode response")
	}
	payload = append(payload, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	n, _ := w.Write(payload)
	return int64(n)
}

// writeAnthropicError writes the Anthropic error envelope. A harness reads
// {"type":"error","error":{"type":...,"message":...}} and shows the message.
func writeAnthropicError(w http.ResponseWriter, status int, message string) int64 {
	kind := "api_error"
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
		kind = "request_too_large"
	case http.StatusTooManyRequests:
		kind = "rate_limit_error"
	}
	payload, err := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]string{
			"type":    kind,
			"message": message,
		},
	})
	if err != nil {
		payload = []byte(`{"type":"error","error":{"type":"api_error","message":"internal error"}}`)
	}
	payload = append(payload, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	n, _ := w.Write(payload)
	return int64(n)
}

// writeAnthropicStream replays one translated message as the server-sent event
// sequence a harness expects: message_start, one block per content block with
// its deltas, message_delta with the stop reason, and message_stop.
func writeAnthropicStream(w http.ResponseWriter, message anthropicResponse) int64 {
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

	emit("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            message.ID,
			"type":          "message",
			"role":          "assistant",
			"model":         message.Model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         anthropicUsage{InputTokens: message.Usage.InputTokens},
		},
	})
	for i, block := range message.Content {
		switch block.Type {
		case "tool_use":
			args, _ := json.Marshal(block.Input)
			emit("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": i,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    block.ID,
					"name":  block.Name,
					"input": map[string]any{},
				},
			})
			// The input arrives as one JSON delta; a harness assembles it the
			// same way it assembles a streamed tool call.
			emit("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": i,
				"delta": map[string]any{
					"type":         "input_json_delta",
					"partial_json": string(args),
				},
			})
		default:
			emit("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         i,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
			if block.Text != "" {
				emit("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": i,
					"delta": map[string]any{"type": "text_delta", "text": block.Text},
				})
			}
		}
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
	}
	emit("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": message.StopReason, "stop_sequence": nil},
		"usage": anthropicUsage{OutputTokens: message.Usage.OutputTokens},
	})
	emit("message_stop", map[string]any{"type": "message_stop"})
	return written
}
