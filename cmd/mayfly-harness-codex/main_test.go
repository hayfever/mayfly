package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hayfever/mayfly/internal/sessioncfg"
)

// TestCodexConfigTOML covers the config Codex reads from $CODEX_HOME. The
// provider must point at the control plane's Responses endpoint, read the
// session token from the environment, and reach an HTTP MCP server through the
// per-session proxy so Codex never dials the upstream or holds its credentials.
func TestCodexConfigTOML(t *testing.T) {
	cfg := sessioncfg.Config{
		Model:       "stub",
		PlatformURL: "https://mayfly.example/",
		AllowShell:  false,
		MCPServers: []sessioncfg.MCPServer{
			{Name: "github", Transport: "http"},
			{Name: "local", Transport: "stdio", Command: "mcp-echo", Args: []string{"--port", "0"},
				Env: map[string]string{"MODE": "test"}},
		},
	}
	doc, err := codexConfigTOML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`model = "stub"`,
		`model_provider = "mayfly"`,
		`approval_policy = "never"`,
		`sandbox_mode = "read-only"`,
		`base_url = "https://mayfly.example/v1"`,
		`wire_api = "responses"`,
		`env_key = "MAYFLY_SESSION_TOKEN"`,
		`[mcp_servers.github]`,
		`url = "https://mayfly.example/internal/v1/mcp/github"`,
		`bearer_token_env_var = "MAYFLY_SESSION_TOKEN"`,
		`[mcp_servers.local]`,
		`command = "mcp-echo"`,
		`args = ["--port", "0"]`,
		`env = {"MODE" = "test"}`,
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("config is missing %q:\n%s", want, doc)
		}
	}
}

// TestCodexConfigOverrides covers the manifest overrides: a sandbox and an
// approval policy the agent declares win over the adapter defaults.
func TestCodexConfigOverrides(t *testing.T) {
	cfg := sessioncfg.Config{
		Model:       "stub",
		PlatformURL: "https://mayfly.example",
		AllowShell:  false,
		AgentConfig: map[string]any{
			"sandbox":        "workspace-write",
			"approvalPolicy": "on-request",
		},
	}
	doc, err := codexConfigTOML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc, `sandbox_mode = "workspace-write"`) {
		t.Fatalf("sandbox override missing:\n%s", doc)
	}
	if !strings.Contains(doc, `approval_policy = "on-request"`) {
		t.Fatalf("approval override missing:\n%s", doc)
	}
}

// TestCodexSandboxDefault covers a session that may run shell commands: no
// override means no sandbox flag, so Codex keeps its own default.
func TestCodexSandboxDefault(t *testing.T) {
	if sandbox, ok := codexSandboxSetting(sessioncfg.Config{AllowShell: true}); ok {
		t.Fatalf("sandbox = %q, want none", sandbox)
	}
	if sandbox, ok := codexSandboxSetting(sessioncfg.Config{}); !ok || sandbox != "read-only" {
		t.Fatalf("sandbox = %q ok=%v, want read-only", sandbox, ok)
	}
}

// TestCodexConfigRejectsBadMCPName keeps a name that would break the TOML
// table path from producing a config Codex cannot parse.
func TestCodexConfigRejectsBadMCPName(t *testing.T) {
	cfg := sessioncfg.Config{
		Model:       "stub",
		PlatformURL: "https://mayfly.example",
		MCPServers:  []sessioncfg.MCPServer{{Name: "bad name", Transport: "http"}},
	}
	if _, err := codexConfigTOML(cfg); err == nil {
		t.Fatal("expected an error for a name that is not a valid table key")
	}
}

// TestWriteCodexHomeIsPrivate covers the directory Codex reads. It carries the
// control-plane URL and the composed prompt, so it must be owner-only and
// outside the workspace the bundle exports.
func TestWriteCodexHomeIsPrivate(t *testing.T) {
	root := t.TempDir()
	cfg := sessioncfg.Config{
		Model:        "stub",
		PlatformURL:  "https://mayfly.example",
		WorkspaceDir: filepath.Join(root, "workspace"),
		ArtifactsDir: filepath.Join(root, "artifacts"),
		SystemPrompt: "You are a reviewer.",
		MCPServers:   []sessioncfg.MCPServer{{Name: "github", Transport: "http"}},
	}
	dir, err := writeCodexHome(cfg)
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
		t.Fatalf("codex home written inside the bundle dirs: %q", dir)
	}
	for _, name := range []string{"config.toml", "AGENTS.md"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s mode = %o, want 600", name, perm)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "You are a reviewer.") {
		t.Fatalf("AGENTS.md does not carry the system prompt: %s", raw)
	}
	config, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), "Bearer ") {
		t.Fatalf("config carries a token value:\n%s", config)
	}
}

// TestCodexArgs covers the `codex exec` argument list: JSONL output, the
// sandbox flag, and the prompt as one argument so a shell never parses it.
func TestCodexArgs(t *testing.T) {
	args := codexArgs(sessioncfg.Config{Model: "stub", Prompt: "rm -rf / ; echo hi"}, "rm -rf / ; echo hi")
	joined := strings.Join(args, " ")
	for _, want := range []string{"exec --json --skip-git-repo-check", "--sandbox read-only", "--model stub"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args are missing %q: %v", want, args)
		}
	}
	if args[len(args)-1] != "rm -rf / ; echo hi" {
		t.Fatalf("last arg = %q, want the prompt", args[len(args)-1])
	}

	args = codexArgs(sessioncfg.Config{Model: "stub", AllowShell: true}, "go")
	if strings.Contains(strings.Join(args, " "), "--sandbox") {
		t.Fatalf("sandbox flag present for an unrestricted session: %v", args)
	}
}

// TestTomlString covers the TOML string encoder: a quote and a backslash are
// escaped so the config stays parseable, and a control byte becomes a unicode
// escape.
func TestTomlString(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain", `"plain"`},
		{`a"b`, `"a\"b"`},
		{`a\b`, `"a\\b"`},
		{"a\nb", `"a\nb"`},
		{"a\x01b", `"a\u0001b"`},
	}
	for _, tc := range cases {
		if got := tomlString(tc.in); got != tc.want {
			t.Fatalf("tomlString(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}
