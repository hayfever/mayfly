package httpapi

import (
	"net/http"
	"time"

	"github.com/hayfever/mayfly/internal/transcript"
)

// apiTranscript is the reading view of one session bundle. The conversation is
// the same message list the runtime recorded, so the browser transcript and the
// CLI transcript show one shape.
type apiTranscript struct {
	Session      apiTranscriptSession `json:"session"`
	Conversation []apiTranscriptEntry `json:"conversation"`
}

// apiTranscriptSession is the session header of a transcript.
type apiTranscriptSession struct {
	ID        string     `json:"id"`
	Agent     string     `json:"agent,omitempty"`
	Model     string     `json:"model,omitempty"`
	Title     string     `json:"title,omitempty"`
	System    string     `json:"system_prompt,omitempty"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

// apiTranscriptEntry is one conversation message. Content is the text the model
// saw. A message that carried image parts reports how many, not the bytes: the
// transcript is a reading view and never re-sends image data.
type apiTranscriptEntry struct {
	Role       string              `json:"role"`
	Content    string              `json:"content,omitempty"`
	ToolCalls  []apiTranscriptCall `json:"tool_calls,omitempty"`
	ToolCallID string              `json:"tool_call_id,omitempty"`
	Images     int                 `json:"images,omitempty"`
}

// apiTranscriptCall is one tool call an assistant message requested.
type apiTranscriptCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

func newAPITranscript(b transcript.Bundle) apiTranscript {
	out := apiTranscript{
		Session: apiTranscriptSession{
			ID:     b.Session.ID,
			Agent:  b.Session.Agent,
			Model:  b.Session.Model,
			Title:  b.Session.Title,
			System: b.Session.System,
		},
		Conversation: make([]apiTranscriptEntry, 0, len(b.Conversation)),
	}
	if !b.Session.CreatedAt.IsZero() {
		created := b.Session.CreatedAt
		out.Session.CreatedAt = &created
	}
	for _, m := range b.Conversation {
		entry := apiTranscriptEntry{
			Role:       m.Role,
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
		}
		for _, call := range m.ToolCalls {
			entry.ToolCalls = append(entry.ToolCalls, apiTranscriptCall{
				ID:        call.ID,
				Name:      call.Function.Name,
				Arguments: call.Function.Arguments,
			})
		}
		for _, part := range m.Parts {
			if part.IsImage() {
				entry.Images++
			}
		}
		out.Conversation = append(out.Conversation, entry)
	}
	return out
}

// sessionTranscript serves the reading view of a finalized session's bundle.
// The bundle is the durable output and its index entry outlives
// sessions.retention, so a session whose record was pruned still answers while
// its artifact exists. The route therefore reads the artifact first and reports
// "session not found" only when neither the record nor the bundle remains.
func (s *Server) sessionTranscript(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	body, _, err := s.mgr.OpenArtifact(r.Context(), id)
	if err != nil {
		// A session that was never created, and one whose record and artifact
		// are both gone, are indistinguishable answers: 404 not found.
		if _, ok := s.mgr.Get(id); ok {
			// The record exists, so the session is still running or failed
			// before finalize stored a bundle.
			writeError(w, http.StatusNotFound, codeNotFound, "artifact not available")
			return
		}
		writeError(w, http.StatusNotFound, codeNotFound, "session not found")
		return
	}
	defer func() { _ = body.Close() }()
	bundle, err := transcript.Read(body)
	if err != nil {
		s.logger.Warn("read transcript bundle", "session", id, "error", err)
		writeError(w, http.StatusBadGateway, codeUnavailable, "transcript is not readable")
		return
	}
	writeJSON(w, http.StatusOK, newAPITranscript(bundle))
}
