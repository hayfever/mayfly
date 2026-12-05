package httpapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/hayfever/mayfly/internal/broker"
	"github.com/hayfever/mayfly/internal/metrics"
)

// anthropicMessages serves the Anthropic Messages API a third-party harness
// speaks, at the path the harness is configured to call. The session token
// authenticates the request, exactly as it does for the chat-completions
// route, and the same admission hook charges the call against the session
// budget.
//
// The route is registered twice: once under /internal/v1 for a harness that
// reads its endpoints from session.json, and once at /v1/messages, which is
// what Claude Code calls when ANTHROPIC_BASE_URL points at the control plane.
func (s *Server) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	// A harness that speaks the Anthropic API sends its key as x-api-key, so
	// that header is the fallback when no bearer token is present.
	token := bearerToken(r)
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	id, ok := s.mgr.SessionIDForToken(token)
	if !ok {
		writeInternalError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	sess, ok := s.mgr.Get(id)
	if !ok {
		writeInternalError(w, http.StatusNotFound, "session not found")
		return
	}
	start := time.Now()
	// reqBytes and maxOut are the reservation the admit hook recorded. A panic
	// after admission is billed as a transport failure, and that charge needs
	// the same reservation the chat-completions route keeps for this reason.
	var (
		res      broker.CallResult
		admitted bool
		refusal  error
		reqBytes int64
		maxOut   int64
	)
	admit := func(bytes, out int64) error {
		if err := s.mgr.AdmitLLM(id, bytes, out); err != nil {
			refusal = err
			return err
		}
		admitted = true
		reqBytes, maxOut = bytes, out
		return nil
	}
	// The charge is settled before the handler returns, and a panic inside the
	// translate path is billed as a transport failure for the same reason as
	// the chat-completions route: the provider may have received the request.
	defer func() {
		if !admitted {
			return
		}
		if p := recover(); p != nil {
			delta, estimated, err := s.mgr.ChargeLLM(id, broker.CallResult{
				Forwarded:    true,
				TransportErr: true,
				ReqBytes:     reqBytes,
				MaxOut:       maxOut,
			})
			if err != nil {
				s.logger.Warn("charge model call after panic", "session", id, "error", err)
			}
			s.metrics.LLMTokens(sess.Model, delta.Prompt, delta.Completion, estimated)
			s.metrics.LLMRequest(sess.Model, metrics.ResultError, time.Since(start))
			panic(p)
		}
		delta, estimated, err := s.mgr.ChargeLLM(id, res)
		if err != nil {
			s.logger.Warn("charge model call", "session", id, "error", err)
		}
		s.metrics.LLMTokens(sess.Model, delta.Prompt, delta.Completion, estimated)
	}()
	res = s.broker.ServeMessages(w, r, sess.Model, admit)
	s.metrics.LLMRequest(sess.Model, llmResult(res, refusal), time.Since(start))
}
