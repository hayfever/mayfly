package httpapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hayfever/mayfly/internal/agents"
	"github.com/hayfever/mayfly/internal/artifact"
	"github.com/hayfever/mayfly/internal/config"
	"github.com/hayfever/mayfly/internal/hub"
	"github.com/hayfever/mayfly/internal/journal"
	"github.com/hayfever/mayfly/internal/project"
	"github.com/hayfever/mayfly/internal/session"
	"github.com/hayfever/mayfly/internal/transcript"
)

// transcriptServer builds a server whose manager runs sessions through a
// recording runner, so a test can read the per-session token the artifact
// upload needs.
func transcriptServer(t *testing.T) (*Server, *recordingRunner) {
	t.Helper()
	cfg := config.Default()
	cfg.AdminToken = "test-admin"
	cfg.Runtime.Backend = "local"
	cfg.Runtime.StateDir = t.TempDir()
	cfg.Runtime.Image = "example/agent:1"
	cfg.Server.InternalURL = "http://mayfly:8080"
	cfg.LLM.Model = "stub"
	// A short reaper tick so a test can observe retention without sleeping a
	// production interval.
	cfg.Runtime.PollInterval = config.Duration(100 * time.Millisecond)
	bundle := &project.Bundle{Agents: []agents.Agent{
		{Definition: agents.Definition{Name: "helper"}, Source: "test"},
	}}
	store, err := artifact.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &recordingRunner{}
	mgr, err := session.New(cfg, bundle, store, hub.New(10), journal.NewMemory(), runner, nil, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, mgr, nil, testLogger()), runner
}

// transcriptBundle builds a session bundle for the transcript route test.
func transcriptBundle(t *testing.T, members map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range members {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// uploadBundle stores the bundle with the session token the runner captured
// and finalizes the session, which is the only path that makes the bundle
// readable.
func uploadBundle(t *testing.T, server *Server, runner *recordingRunner, id string, bundle []byte) {
	t.Helper()
	runner.mu.Lock()
	token := runner.tokens[id]
	runner.mu.Unlock()
	if token == "" {
		t.Fatal("the runner recorded no token for " + id)
	}
	sum := sha256.Sum256(bundle)
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/sessions/"+id+"/artifacts", bytes.NewReader(bundle))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Mayfly-SHA256", hex.EncodeToString(sum[:]))
	req.ContentLength = int64(len(bundle))
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("artifact upload status = %d body=%s", rec.Code, rec.Body.String())
	}
	if err := server.mgr.Complete(id, token, "completed", "closed", ""); err != nil {
		t.Fatal(err)
	}
}

func TestSessionTranscriptReadsStoredBundle(t *testing.T) {
	server, runner := transcriptServer(t)
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "triage it", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, transcriptBundle(t, map[string]string{
		"session.json": `{"session_id":"` + sess.ID + `","agent":"helper","model":"stub","title":"Probe","system_prompt":"Investigate.\n"}`,
		"conversation.jsonl": strings.Join([]string{
			`{"role":"user","content":"triage it"}`,
			`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"hi\"}"}}]}`,
			`{"role":"tool","tool_call_id":"c1","content":"hi"}`,
		}, "\n") + "\n",
	}))

	rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/"+sess.ID+"/transcript", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got apiTranscript
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Session.ID != sess.ID || got.Session.Agent != "helper" || got.Session.Model != "stub" {
		t.Fatalf("session header = %+v", got.Session)
	}
	if got.Session.System != "Investigate.\n" || got.Session.CreatedAt != nil {
		t.Fatalf("session text = %+v", got.Session)
	}
	if len(got.Conversation) != 3 {
		t.Fatalf("messages = %d, want 3", len(got.Conversation))
	}
	if got.Conversation[0].Role != "user" || got.Conversation[0].Content != "triage it" {
		t.Fatalf("first message = %+v", got.Conversation[0])
	}
	call := got.Conversation[1].ToolCalls
	if len(call) != 1 || call[0].Name != "echo" || call[0].ID != "c1" {
		t.Fatalf("tool call = %+v", call)
	}
	if got.Conversation[2].ToolCallID != "c1" || got.Conversation[2].Content != "hi" {
		t.Fatalf("tool result = %+v", got.Conversation[2])
	}
}

func TestSessionTranscriptCountsImagesWithoutBytes(t *testing.T) {
	server, runner := transcriptServer(t)
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "look", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	// The base64 payload stands in for the image bytes the runtime stores.
	const image = "iVBORw0KGgoAAAANSUhEUg=="
	uploadBundle(t, server, runner, sess.ID, transcriptBundle(t, map[string]string{
		"session.json":       `{"session_id":"` + sess.ID + `"}`,
		"conversation.jsonl": `{"role":"tool","tool_call_id":"c1","parts":[{"type":"image","mime_type":"image/png","data":"` + image + `"},{"type":"text","text":"see screenshot"}]}` + "\n",
	}))

	rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/"+sess.ID+"/transcript", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, image) || strings.Contains(body, "image/png") {
		t.Fatalf("transcript carries image bytes: %s", body)
	}
	var got apiTranscript
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Conversation) != 1 || got.Conversation[0].Images != 1 {
		t.Fatalf("conversation = %+v", got.Conversation)
	}
}

func TestSessionTranscriptBeforeFinalizeIsNotFound(t *testing.T) {
	server, mgr := sessionServer(t, 1)
	id := mgr.List()[0].ID
	rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/"+id+"/transcript", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeEnvelope(t, rec); body.Code != codeNotFound {
		t.Fatalf("code = %q", body.Code)
	}
}

func TestSessionTranscriptUnknownSessionIsNotFound(t *testing.T) {
	server, _ := sessionServer(t, 0)
	rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/missing/transcript", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeEnvelope(t, rec); body.Code != codeNotFound || body.Message != "session not found" {
		t.Fatalf("envelope = %+v", body)
	}
}

// TestTranscriptRouteMatchesCLIReader pins the shared parser: the API response
// and the CLI transcript render one bundle to the same message order.
func TestTranscriptRouteMatchesCLIReader(t *testing.T) {
	raw := transcriptBundle(t, map[string]string{
		"session.json":       `{"session_id":"s1","agent":"helper"}`,
		"conversation.jsonl": `{"role":"user","content":"one"}` + "\n" + `{"role":"assistant","content":"two"}` + "\n",
	})
	b, err := transcript.Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	view := newAPITranscript(b)
	if len(view.Conversation) != len(b.Conversation) {
		t.Fatalf("view has %d messages, bundle has %d", len(view.Conversation), len(b.Conversation))
	}
	for i, entry := range view.Conversation {
		if entry.Role != b.Conversation[i].Role || entry.Content != b.Conversation[i].Content {
			t.Fatalf("message %d = %+v, bundle = %+v", i, entry, b.Conversation[i])
		}
	}
}

// TestTranscriptSurvivesRecordPruning pins the artifact lifetime the spec
// promises. sessions.retention prunes a finished session record and the
// artifact index outlives it, so GET /artifact keeps answering; the transcript
// reads that same bundle and must answer too. A route that checks the record
// first would report "session not found" for a bundle that still downloads.
func TestTranscriptSurvivesRecordPruning(t *testing.T) {
	server, runner := transcriptServer(t)
	server.cfg.Sessions.Retention = config.Duration(time.Second)
	server.cfg.Artifacts.IndexRetention = 0
	// The reaper runs from Start, so start it: a Manager built by hand has no
	// maintenance goroutine and would never forget the session.
	if err := server.mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.mgr.Shutdown(context.Background()) })
	sess, err := server.mgr.Create(context.Background(), session.CreateOptions{Prompt: "keep me", Agent: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	uploadBundle(t, server, runner, sess.ID, transcriptBundle(t, map[string]string{
		"session.json":       `{"session_id":"` + sess.ID + `"}`,
		"conversation.jsonl": `{"role":"user","content":"hi"}` + "\n",
	}))
	// The artifact and the transcript both answer while the record is live.
	if rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/"+sess.ID+"/transcript", ""); rec.Code != http.StatusOK {
		t.Fatalf("transcript before prune = %d body=%s", rec.Code, rec.Body.String())
	}

	// The reaper forgets a session past sessions.retention and keeps the
	// artifact index, which the next assertion proves. Wait for it rather than
	// reaching into the manager.
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, ok := server.mgr.Get(sess.ID); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the reaper never forgot the session")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/"+sess.ID+"/artifact", ""); rec.Code != http.StatusOK {
		t.Fatalf("artifact after prune = %d, so the premise is wrong", rec.Code)
	}
	rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/"+sess.ID+"/transcript", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("transcript after prune = %d body=%s; the bundle still downloads", rec.Code, rec.Body.String())
	}
}

// TestTranscriptUnknownSessionIsNotFoundBeforeArtifact covers a session that
// never existed, which has neither a record nor a bundle.
func TestTranscriptUnknownSessionIsNotFoundBeforeArtifact(t *testing.T) {
	server, _ := transcriptServer(t)
	rec := adminRequest(t, server.Handler(), http.MethodGet, "/api/v1/sessions/nosuchid/transcript", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
	if body := decodeEnvelope(t, rec); body.Code != codeNotFound {
		t.Fatalf("code = %q", body.Code)
	}
}
