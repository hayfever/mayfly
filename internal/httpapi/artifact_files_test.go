package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/hayfever/mayfly/internal/agents"
	"github.com/hayfever/mayfly/internal/artifact"
	"github.com/hayfever/mayfly/internal/config"
	"github.com/hayfever/mayfly/internal/hub"
	"github.com/hayfever/mayfly/internal/journal"
	"github.com/hayfever/mayfly/internal/project"
	"github.com/hayfever/mayfly/internal/session"
	"github.com/hayfever/mayfly/internal/transcript"
)

// artifactFilesBundle is a finalized bundle with a small workspace.
func artifactFilesBundle(t *testing.T, id string) []byte {
	t.Helper()
	return transcriptBundle(t, map[string]string{
		"session.json":              `{"session_id":"` + id + `"}`,
		"conversation.jsonl":        `{"role":"user","content":"hi"}` + "\n",
		"files/postmortem.md":       "# Postmortem\n",
		"files/review.md":           "Looks good.\n",
		"files/src/main.go":         "package main\n",
		"files/data.bin":            "head\x00tail",
		"files/nested/deep/log.txt": "line\n",
	})
}

func TestArtifactFilesListsWorkspace(t *testing.T) {
	server, runner := transcriptServer(t)
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "go", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, artifactFilesBundle(t, sess.ID))

	rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/"+sess.ID+"/artifact/files", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got apiArtifactFileList
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{"data.bin", "nested/deep/log.txt", "postmortem.md", "review.md", "src/main.go"}
	if len(got.Files) != len(want) {
		t.Fatalf("files = %+v, want %v", got.Files, want)
	}
	for i, path := range want {
		if got.Files[i].Path != path {
			t.Fatalf("file %d = %q, want %q (sorted by path)", i, got.Files[i].Path, path)
		}
	}
	if got.Files[0].Size != int64(len("head\x00tail")) {
		t.Fatalf("size = %d, want %d", got.Files[0].Size, len("head\x00tail"))
	}
}

func TestArtifactFileReturnsText(t *testing.T) {
	server, runner := transcriptServer(t)
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "go", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, artifactFilesBundle(t, sess.ID))

	rec := adminRequest(t, server.Handler(), http.MethodGet,
		"/api/v1/sessions/"+sess.ID+"/artifact/file?path=postmortem.md", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got transcript.FileContent
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Path != "postmortem.md" || got.Content != "# Postmortem\n" {
		t.Fatalf("file = %+v", got)
	}
	if got.Binary || got.Truncated {
		t.Fatalf("flags = binary %v truncated %v", got.Binary, got.Truncated)
	}
}

// TestArtifactFileBinaryHasNoContent covers the preview contract: a binary file
// answers 200 with Binary set and Content omitted, so the UI can point at the
// download instead of decoding bytes.
func TestArtifactFileBinaryHasNoContent(t *testing.T) {
	server, runner := transcriptServer(t)
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "go", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, artifactFilesBundle(t, sess.ID))

	rec := adminRequest(t, server.Handler(), http.MethodGet,
		"/api/v1/sessions/"+sess.ID+"/artifact/file?path=data.bin", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); bodyContainsField(body, "content") {
		t.Fatalf("a binary preview carries content: %s", body)
	}
	var got transcript.FileContent
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Binary || got.Content != "" {
		t.Fatalf("file = %+v, want binary with no content", got)
	}
}

func TestArtifactFileNestedPath(t *testing.T) {
	server, runner := transcriptServer(t)
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "go", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, artifactFilesBundle(t, sess.ID))

	rec := adminRequest(t, server.Handler(), http.MethodGet,
		"/api/v1/sessions/"+sess.ID+"/artifact/file?path=nested/deep/log.txt", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got transcript.FileContent
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Path != "nested/deep/log.txt" || got.Content != "line\n" {
		t.Fatalf("file = %+v", got)
	}
}

func TestArtifactFileMissingQueryIsBadRequest(t *testing.T) {
	server, runner := transcriptServer(t)
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "go", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, artifactFilesBundle(t, sess.ID))

	rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/"+sess.ID+"/artifact/file", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeEnvelope(t, rec); body.Code != codeInvalidRequest {
		t.Fatalf("code = %q", body.Code)
	}
}

func TestArtifactFileRejectsTraversal(t *testing.T) {
	server, runner := transcriptServer(t)
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "go", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, artifactFilesBundle(t, sess.ID))

	for _, bad := range []string{"../secret", "/etc/passwd", "a/../../b"} {
		rec := adminRequest(t, server.Handler(), http.MethodGet,
			"/api/v1/sessions/"+sess.ID+"/artifact/file?path="+bad, "")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("path %q: status = %d body=%s", bad, rec.Code, rec.Body.String())
			continue
		}
		if body := decodeEnvelope(t, rec); body.Code != codeInvalidRequest {
			t.Errorf("path %q: code = %q", bad, body.Code)
		}
	}
}

func TestArtifactFileMissingFileIsNotFound(t *testing.T) {
	server, runner := transcriptServer(t)
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "go", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, artifactFilesBundle(t, sess.ID))

	rec := adminRequest(t, server.Handler(), http.MethodGet,
		"/api/v1/sessions/"+sess.ID+"/artifact/file?path=absent.md", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeEnvelope(t, rec); body.Code != codeNotFound || body.Message != "file not found" {
		t.Fatalf("envelope = %+v", body)
	}
}

// TestArtifactFilesBeforeFinalizeIsNotFound covers a live record with no stored
// bundle. The route reads the artifact first, like the transcript route.
func TestArtifactFilesBeforeFinalizeIsNotFound(t *testing.T) {
	server, mgr := sessionServer(t, 1)
	id := mgr.List()[0].ID
	for _, target := range []string{
		"/api/v1/sessions/" + id + "/artifact/files",
		"/api/v1/sessions/" + id + "/artifact/file?path=postmortem.md",
	} {
		rec := adminRequest(t, server.Handler(), http.MethodGet, target, "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d body=%s", target, rec.Code, rec.Body.String())
		}
		if body := decodeEnvelope(t, rec); body.Code != codeNotFound || body.Message != "artifact not available" {
			t.Fatalf("%s: envelope = %+v", target, body)
		}
	}
}

func TestArtifactFilesUnknownSessionIsNotFound(t *testing.T) {
	server, _ := transcriptServer(t)
	for _, target := range []string{
		"/api/v1/sessions/nosuchid/artifact/files",
		"/api/v1/sessions/nosuchid/artifact/file?path=postmortem.md",
	} {
		rec := adminRequest(t, server.Handler(), http.MethodGet, target, "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d", target, rec.Code)
		}
		if body := decodeEnvelope(t, rec); body.Code != codeNotFound || body.Message != "session not found" {
			t.Fatalf("%s: envelope = %+v", target, body)
		}
	}
}

// corruptStore serves valid uploads but returns undecodable bytes on read, so a
// test can prove the route reports an unreadable bundle rather than an empty
// list. The bundle download itself would carry the same corruption.
type corruptStore struct{ artifact.Store }

func (corruptStore) Get(context.Context, string) (io.ReadCloser, int64, error) {
	body := []byte("not a gzip tar")
	return io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
}

// TestArtifactFilesUnreadableBundleIsUnavailable covers a bundle the store
// returns that is not a gzip tar: the route reports 502, not a 200 with an
// empty list.
func TestArtifactFilesUnreadableBundleIsUnavailable(t *testing.T) {
	cfg := config.Default()
	cfg.AdminToken = "test-admin"
	cfg.Runtime.Backend = "local"
	cfg.Runtime.StateDir = t.TempDir()
	cfg.Runtime.Image = "example/agent:1"
	cfg.Server.InternalURL = "http://mayfly:8080"
	cfg.LLM.Model = "stub"
	projectBundle := &project.Bundle{Agents: []agents.Agent{
		{Definition: agents.Definition{Name: "helper"}, Source: "test"},
	}}
	store, err := artifact.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &recordingRunner{}
	mgr, err := session.New(cfg, projectBundle, corruptStore{store}, hub.New(10), journal.NewMemory(), runner, nil, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	server := New(cfg, mgr, nil, testLogger())
	sess, err := mgr.Create(context.Background(), session.CreateOptions{Prompt: "go", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, artifactFilesBundle(t, sess.ID))

	for _, target := range []string{
		"/api/v1/sessions/" + sess.ID + "/artifact/files",
		"/api/v1/sessions/" + sess.ID + "/artifact/file?path=postmortem.md",
	} {
		rec := adminRequest(t, server.Handler(), http.MethodGet, target, "")
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s: status = %d body=%s", target, rec.Code, rec.Body.String())
		}
		if body := decodeEnvelope(t, rec); body.Code != codeUnavailable {
			t.Fatalf("%s: code = %q", target, body.Code)
		}
	}
}

// bodyContainsField reports whether a JSON body carries the named top-level
// field, which distinguishes an omitted "content" from an empty one.
func bodyContainsField(body, field string) bool {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return false
	}
	_, ok := raw[field]
	return ok
}
