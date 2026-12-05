package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hayfever/mayfly/internal/sessioncfg"
)

// TestMCPConfigDocument covers the --mcp-config document built from
// session.json. An HTTP server must point at the control plane's per-session
// MCP route with the session token, so Claude Code never dials the upstream or
// holds its credentials. A stdio server is started by Claude Code itself.
func TestMCPConfigDocument(t *testing.T) {
	cfg := sessioncfg.Config{
		PlatformURL: "https://mayfly.example/",
		MCPServers: []sessioncfg.MCPServer{
			{Name: "github", Transport: "http"},
			{Name: "local", Transport: "stdio", Command: "mcp-echo", Args: []string{"--port", "0"},
				Env: map[string]string{"MODE": "test"}},
		},
	}
	raw, err := mcpConfigDocument(cfg, "tok")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	github, ok := doc.MCPServers["github"]
	if !ok {
		t.Fatalf("github server missing: %s", raw)
	}
	if github.Type != "http" {
		t.Fatalf("github type = %q", github.Type)
	}
	if want := "https://mayfly.example/internal/v1/mcp/github"; github.URL != want {
		t.Fatalf("github url = %q, want %q", github.URL, want)
	}
	if got := github.Headers["Authorization"]; got != "Bearer tok" {
		t.Fatalf("github authorization = %q", got)
	}
	local, ok := doc.MCPServers["local"]
	if !ok {
		t.Fatalf("local server missing: %s", raw)
	}
	if local.Type != "stdio" || local.Command != "mcp-echo" || strings.Join(local.Args, " ") != "--port 0" {
		t.Fatalf("local server = %+v", local)
	}
	if local.Env["MODE"] != "test" {
		t.Fatalf("local env = %+v", local.Env)
	}
}

// TestWriteMCPConfigIsPrivate covers the file Claude Code reads. It carries the
// session token, so it must be owner-only and outside the workspace the bundle
// exports.
func TestWriteMCPConfigIsPrivate(t *testing.T) {
	root := t.TempDir()
	cfg := sessioncfg.Config{
		PlatformURL:  "https://mayfly.example",
		WorkspaceDir: filepath.Join(root, "workspace"),
		ArtifactsDir: filepath.Join(root, "artifacts"),
		MCPServers:   []sessioncfg.MCPServer{{Name: "github", Transport: "http"}},
	}
	path, err := writeMCPConfig(cfg, "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(path) }()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mode = %o, want 600", perm)
	}
	if dir := filepath.Dir(path); dir != filepath.Clean(os.TempDir()) {
		t.Fatalf("dir = %q, want %q", dir, os.TempDir())
	}
	if strings.HasPrefix(path, cfg.WorkspaceDir) || strings.HasPrefix(path, cfg.ArtifactsDir) {
		t.Fatalf("config written inside the bundle dirs: %q", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Bearer tok") {
		t.Fatalf("file does not carry the token: %s", raw)
	}
}
