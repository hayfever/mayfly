package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hayfever/mayfly/internal/sessioncfg"
)

// testConfig is a complete session config for the adapter tests.
func testConfig() sessioncfg.Config {
	return sessioncfg.Config{
		Version:      1,
		SessionID:    "s1",
		Prompt:       "Fix the failing deploy",
		Agent:        "pi",
		Harness:      "pi",
		SystemPrompt: "You are the Pi agent.",
		Model:        "gpt-test",
		PlatformURL:  "https://mayfly.example",
		LLMBaseURL:   "https://mayfly.example/internal/v1/llm",
		WorkspaceDir: "/workspace",
		ArtifactsDir: "/artifacts",
		AllowShell:   true,
	}
}

// TestPiModelsDocument covers the models.json document. Pi needs a provider
// entry with baseUrl, api, and apiKey for a provider it does not know, and the
// key must name the environment variable so the token is never written to disk.
func TestPiModelsDocument(t *testing.T) {
	cfg := testConfig()
	raw, err := json.Marshal(piModels(cfg))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Providers map[string]struct {
			BaseURL string `json:"baseUrl"`
			API     string `json:"api"`
			APIKey  string `json:"apiKey"`
			Models  []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	provider, ok := doc.Providers["mayfly"]
	if !ok {
		t.Fatalf("mayfly provider missing: %s", raw)
	}
	if provider.BaseURL != cfg.LLMBaseURL {
		t.Fatalf("baseUrl = %q, want %q", provider.BaseURL, cfg.LLMBaseURL)
	}
	if provider.API != "openai-completions" {
		t.Fatalf("api = %q", provider.API)
	}
	if provider.APIKey != sessioncfg.EnvToken {
		t.Fatalf("apiKey = %q, want %q", provider.APIKey, sessioncfg.EnvToken)
	}
	if len(provider.Models) != 1 || provider.Models[0].ID != cfg.Model || provider.Models[0].Name != cfg.Model {
		t.Fatalf("models = %+v", provider.Models)
	}
}

// TestWritePiAgentDirIsPrivate covers the agent directory Pi reads. The
// directory is owner-only and outside the workspace and artifact directories the
// bundle exports.
func TestWritePiAgentDirIsPrivate(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig()
	cfg.WorkspaceDir = filepath.Join(root, "workspace")
	cfg.ArtifactsDir = filepath.Join(root, "artifacts")

	dir, err := writePiAgentDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dir mode = %o, want 700", perm)
	}
	if strings.HasPrefix(dir, cfg.WorkspaceDir) || strings.HasPrefix(dir, cfg.ArtifactsDir) {
		t.Fatalf("agent dir inside the bundle dirs: %q", dir)
	}

	path := filepath.Join(dir, "models.json")
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("file mode = %o, want 600", perm)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), cfg.LLMBaseURL) {
		t.Fatalf("models.json does not carry the broker URL: %s", raw)
	}
}

// TestPiArgs covers the invocation. The provider, model, JSON mode, composed
// system prompt, and explicit tool allowlist must all reach Pi, and the prompt
// must come last so option parsing cannot swallow a leading dash.
func TestPiArgs(t *testing.T) {
	cfg := testConfig()
	args := piArgs(cfg)

	joined := strings.Join(args[:len(args)-1], " ")
	for _, want := range []string{
		"--provider mayfly",
		"--model " + cfg.Model,
		"--mode json",
		"--system-prompt " + "You are the Pi agent.",
		"--no-session",
		"--tools read,grep,find,ls,edit,write,bash",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args %q missing %q", joined, want)
		}
	}
	if last := args[len(args)-1]; last != cfg.Prompt {
		t.Fatalf("last arg = %q, want the prompt %q", last, cfg.Prompt)
	}
	// provider(2), model(2), mode(2), system prompt(2), --no-session(1),
	// tools(2), prompt(1).
	if len(args) != 12 {
		t.Fatalf("args = %d (%q), want 12", len(args), args)
	}
}

// TestPiArgsThinking covers the thinking level. It is passed only when the
// manifest sets it, and it follows the option that selects the model.
func TestPiArgsThinking(t *testing.T) {
	cfg := testConfig()
	cfg.AgentConfig = map[string]any{"thinking": "high"}
	args := piArgs(cfg)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--thinking high") {
		t.Fatalf("args %q missing the thinking level", joined)
	}

	cfg.AgentConfig = map[string]any{}
	if joined := strings.Join(piArgs(cfg), " "); strings.Contains(joined, "--thinking") {
		t.Fatalf("args %q carry a thinking level the manifest did not set", joined)
	}
}

// TestPiToolListShellAccess covers the shell guard. Pi's bash tool runs inside
// the container and bypasses the tool gateway, so a session the manifest denies
// shell access must not receive it.
func TestPiToolListShellAccess(t *testing.T) {
	cfg := testConfig()
	cfg.AllowShell = true
	if got := piToolList(cfg); !strings.Contains(got, "bash") {
		t.Fatalf("allowShell tool list = %q, want bash", got)
	}
	cfg.AllowShell = false
	got := piToolList(cfg)
	if strings.Contains(got, "bash") {
		t.Fatalf("denied tool list = %q, must not carry bash", got)
	}
	for _, tool := range []string{"read", "grep", "find", "ls", "edit", "write"} {
		if !strings.Contains(got, tool) {
			t.Fatalf("denied tool list = %q, missing %q", got, tool)
		}
	}
}
