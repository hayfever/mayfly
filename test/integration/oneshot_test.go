package integration

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/hayfever/mayfly/internal/artifact"
	"github.com/hayfever/mayfly/internal/config"
	"github.com/hayfever/mayfly/internal/gateway"
	"github.com/hayfever/mayfly/internal/httpapi"
	"github.com/hayfever/mayfly/internal/hub"
	"github.com/hayfever/mayfly/internal/journal"
	"github.com/hayfever/mayfly/internal/model"
	"github.com/hayfever/mayfly/internal/runner"
	"github.com/hayfever/mayfly/internal/session"
	"github.com/hayfever/mayfly/internal/stub"
)

// TestLocalOneShotClosesAfterResume covers one-shot end to end on the local
// backend. A session created with one_shot closes itself after its first turn,
// with no close request and with the artifact exported. The test kills the
// runtime mid-turn first, so the replacement resumes the journaled turn from
// session.json and closes once that turn finishes.
func TestLocalOneShotClosesAfterResume(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	agentBin := buildAgent(t, root)

	llmServer := httptest.NewServer(resumeLLM())
	defer llmServer.Close()
	mcpServer := httptest.NewServer(stub.MCPHandler())
	defer mcpServer.Close()

	ts := httptest.NewUnstartedServer(nil)
	addr := ts.Listener.Addr().String()
	cfg := testConfig(t, root, agentBin, addr, llmServer.URL, mcpServer.URL)
	cfg.Journal = config.JournalConfig{Backend: "memory"}
	cfg.Sessions.MaxRestarts = 2
	// The idle timer must not be what closes the session: one-shot does.
	cfg.Sessions.IdleTimeout = 0

	store, err := artifact.New(context.Background(), cfg.Artifacts)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	local, err := runner.NewLocal(cfg.Runtime.AgentBinary, cfg.Runtime.StateDir, logger)
	if err != nil {
		t.Fatal(err)
	}
	journalStore := journal.NewMemory()
	mgr, err := session.New(cfg, testBundle(t, cfg), store, hub.New(1000), journalStore, local, nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	toolGateway := gateway.New(gateway.Options{
		Ledger: journalStore,
		Logger: logger,
		MCPServer: func(name string) (config.MCPServerConfig, bool) {
			for _, server := range cfg.MCP.Servers {
				if server.Name == name {
					return server, true
				}
			}
			return config.MCPServerConfig{}, false
		},
	})
	mgr.SetGateway(toolGateway)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}

	ts.Config.Handler = httpapi.New(cfg, mgr, nil, logger, httpapi.WithGateway(toolGateway)).Handler()
	ts.Start()
	defer ts.Close()
	defer mgr.Shutdown(context.Background())
	base := ts.URL

	prompt := "One shot probe " + strconv.FormatInt(time.Now().UnixNano(), 36)
	resp, err := admin(http.MethodPost, base+"/api/v1/sessions", map[string]any{
		"prompt":   prompt,
		"agent":    "triage",
		"one_shot": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var created sessionResponse
	decode(t, resp, &created)
	id := created.Session.ID
	if id == "" {
		t.Fatal("session id is empty")
	}
	if !created.Session.OneShot {
		t.Fatal("created session does not report one_shot")
	}

	// Wait for the completed tool step, then kill the runtime while the
	// assistant reply is in flight. The replacement must resume the turn.
	eventually(t, 30*time.Second, "journaled tool step", func() (bool, string) {
		last, err := journalStore.LastTurn(context.Background(), id)
		if err != nil || last == 0 {
			return false, "no turn yet"
		}
		entries, err := journalStore.Turn(context.Background(), id, last)
		if err != nil {
			return false, err.Error()
		}
		return len(entries) > 2 && entries[2].Name == "tool:mcp_echo_echo", "steps"
	})
	cfgPath := filepath.Join(cfg.Runtime.StateDir, "sessions", id, "session.json")
	killChildren(t, cfgPath, syscall.SIGTERM)

	// No close request is made anywhere below: the session must reach
	// completed on its own.
	var final sessionResponse
	eventually(t, 90*time.Second, "one-shot auto-close", func() (bool, string) {
		resp, err := admin(http.MethodGet, base+"/api/v1/sessions/"+id, nil)
		if err != nil {
			return false, err.Error()
		}
		decode(t, resp, &final)
		switch final.Session.Status {
		case model.StatusCompleted:
			return true, "completed"
		case model.StatusFailed, model.StatusExpired:
			t.Fatalf("session ended as %s: %s", final.Session.Status, final.Session.Error)
		}
		return false, string(final.Session.Status)
	})
	if !final.Session.OneShot {
		t.Fatal("finished session lost one_shot")
	}
	if final.Session.Artifact == nil {
		t.Fatal("one-shot session has no artifact")
	}

	// The replacement reads session.json, so the flag must be there.
	rawConfig, err := os.ReadFile(filepath.Join(cfg.Runtime.StateDir, "sessions", id, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	var runtimeCfg struct {
		OneShot bool `json:"one_shot"`
	}
	if err := json.Unmarshal(rawConfig, &runtimeCfg); err != nil {
		t.Fatal(err)
	}
	if !runtimeCfg.OneShot {
		t.Fatal("session.json does not carry one_shot")
	}

	// The artifact is the completed bundle, exported without a close request.
	resp, err = admin(http.MethodGet, base+"/api/v1/sessions/"+id+"/artifact", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	entries := readBundle(t, raw)
	var manifest struct {
		Status  string `json:"status"`
		Partial bool   `json:"partial"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(entries["manifest.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Status != "completed" || manifest.Partial {
		t.Fatalf("manifest = %+v", manifest)
	}
	if manifest.Reason != "completed" {
		t.Fatalf("manifest reason = %q, want completed", manifest.Reason)
	}
	// The resumed turn ran once: the echo result appears once in the
	// conversation, and the user message was not duplicated.
	conversation := string(entries["conversation.jsonl"])
	if got := countOccurrences(conversation, `"content":"echo: hello"`); got != 1 {
		t.Fatalf("tool result appears %d times, want 1: %s", got, conversation)
	}
	if got := countOccurrences(conversation, prompt); got != 1 {
		t.Fatalf("user message appears %d times, want 1", got)
	}
}

func countOccurrences(haystack, needle string) int {
	count := 0
	for i := 0; i+len(needle) <= len(haystack); {
		if haystack[i:i+len(needle)] == needle {
			count++
			i += len(needle)
			continue
		}
		i++
	}
	return count
}
