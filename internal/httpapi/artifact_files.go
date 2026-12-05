package httpapi

import (
	"errors"
	"net/http"

	"github.com/hayfever/mayfly/internal/transcript"
)

// apiArtifactFileList is the workspace index of one stored bundle. The entries
// are the regular files under files/, sorted by path.
type apiArtifactFileList struct {
	Files []transcript.FileEntry `json:"files"`
}

// sessionArtifactFiles serves the workspace file index of a finalized session.
func (s *Server) sessionArtifactFiles(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	body, _, err := s.mgr.OpenArtifact(r.Context(), id)
	if err != nil {
		s.writeMissingBundle(w, id)
		return
	}
	defer func() { _ = body.Close() }()
	files, err := transcript.ListFiles(body)
	if err != nil {
		s.logger.Warn("list bundle files", "session", id, "error", err)
		writeError(w, http.StatusBadGateway, codeUnavailable, "artifact bundle is not readable")
		return
	}
	writeJSON(w, http.StatusOK, apiArtifactFileList{Files: files})
}

// sessionArtifactFile serves one workspace file from a finalized session. The
// path is relative to the workspace root and arrives in ?path. A binary or
// oversized file still answers, with Binary or Truncated set and no content.
func (s *Server) sessionArtifactFile(w http.ResponseWriter, r *http.Request) {
	relPath := r.URL.Query().Get("path")
	if relPath == "" {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, "path is required")
		return
	}
	id := r.PathValue("id")
	body, _, err := s.mgr.OpenArtifact(r.Context(), id)
	if err != nil {
		s.writeMissingBundle(w, id)
		return
	}
	defer func() { _ = body.Close() }()
	content, err := transcript.ReadFile(body, relPath, transcript.DefaultFileMaxBytes)
	if err != nil {
		switch {
		case errors.Is(err, transcript.ErrInvalidPath):
			writeError(w, http.StatusBadRequest, codeInvalidRequest, "path must be a relative workspace path without '..'")
		case errors.Is(err, transcript.ErrFileNotFound):
			writeError(w, http.StatusNotFound, codeNotFound, "file not found")
		default:
			s.logger.Warn("read bundle file", "session", id, "path", relPath, "error", err)
			writeError(w, http.StatusBadGateway, codeUnavailable, "artifact bundle is not readable")
		}
		return
	}
	writeJSON(w, http.StatusOK, content)
}

// writeMissingBundle answers a route whose bundle is absent. It mirrors
// sessionTranscript: the artifact is consulted first, so a pruned record with
// a live bundle still answers, and a record with no bundle yet reads as
// "artifact not available". An unknown id has neither, so it is 404 too.
func (s *Server) writeMissingBundle(w http.ResponseWriter, id string) {
	if _, ok := s.mgr.Get(id); ok {
		writeError(w, http.StatusNotFound, codeNotFound, "artifact not available")
		return
	}
	writeError(w, http.StatusNotFound, codeNotFound, "session not found")
}
