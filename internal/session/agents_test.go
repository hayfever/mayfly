package session

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/hayfever/mayfly/internal/agents"
	"github.com/hayfever/mayfly/internal/config"
	"github.com/hayfever/mayfly/internal/hub"
	"github.com/hayfever/mayfly/internal/journal"
	"github.com/hayfever/mayfly/internal/plugin"
	"github.com/hayfever/mayfly/internal/project"
)

func pluginTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Runtime.StateDir = t.TempDir()
	return cfg
}

func pluginTestBundle(manifests []plugin.Manifest, agentList ...agents.Agent) *project.Bundle {
	bundle := &project.Bundle{Agents: agentList, Plugins: map[string]plugin.Manifest{}}
	for _, manifest := range manifests {
		if manifest.Scope == "" {
			manifest.Scope = "shared"
		}
		bundle.Plugins[manifest.Name] = manifest
	}
	return bundle
}

func agentSelectingPlugins(name string, names ...string) agents.Agent {
	return agents.Agent{
		Source:     "agents.yaml",
		Definition: agents.Definition{Name: name, Plugins: &names},
	}
}

func testPlugin(name string, placement plugin.Placement, tools ...string) plugin.Manifest {
	manifest := plugin.Manifest{Name: name, Placement: placement, Origin: name + "/plugin.yaml"}
	for _, tool := range tools {
		manifest.Tools = append(manifest.Tools, plugin.Tool{Name: tool})
	}
	return manifest
}

func validatePlugins(t *testing.T, cfg *config.Config, bundle *project.Bundle) error {
	t.Helper()
	return Validate(cfg, bundle)
}

func TestAgentUnknownPlugin(t *testing.T) {
	cfg := pluginTestConfig(t)
	bundle := pluginTestBundle(nil, agentSelectingPlugins("writer", "ghost"))
	err := validatePlugins(t, cfg, bundle)
	if err == nil || !strings.Contains(err.Error(), `agent "writer" references unknown plugin "ghost"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestAgentPluginScope(t *testing.T) {
	cfg := pluginTestConfig(t)
	private := testPlugin("notify", plugin.Sidecar, "post")
	private.Scope = "agent:other"
	bundle := pluginTestBundle([]plugin.Manifest{private}, agentSelectingPlugins("writer", "notify"))
	err := validatePlugins(t, cfg, bundle)
	if err == nil || !strings.Contains(err.Error(), `agent "writer" references plugin "notify" from another scope`) {
		t.Fatalf("err = %v", err)
	}

	private.Scope = "agent:writer"
	if err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{private}, agentSelectingPlugins("writer", "notify"))); err != nil {
		t.Fatalf("owner: %v", err)
	}
}

func TestAgentPluginHarness(t *testing.T) {
	cfg := pluginTestConfig(t)
	manifest := testPlugin("notify", plugin.Sidecar, "post")
	agent := agentSelectingPlugins("writer", "notify")
	agent.Harness = "pi"
	err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{manifest}, agent))
	if err == nil || !strings.Contains(err.Error(), `uses harness "pi"; plugins need the built-in harness`) {
		t.Fatalf("err = %v", err)
	}

	agent.Harness = "mayfly"
	if err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{manifest}, agent)); err != nil {
		t.Fatalf("mayfly harness: %v", err)
	}
}

func TestAgentPluginSecretsWithShell(t *testing.T) {
	manifest := testPlugin("notify", plugin.Inline, "post")
	manifest.Secrets = []plugin.Secret{{Env: "NOTIFY_WEBHOOK_URL", Secret: "mayfly-plugin-notify", Key: "webhook-url"}}
	shell := true
	agent := agentSelectingPlugins("writer", "notify")
	agent.AllowShell = &shell

	for _, tc := range []struct {
		placement plugin.Placement
		backend   string
		want      string
	}{
		{plugin.Inline, "kubernetes", "stores its secrets in the agent container; use placement: sidecar"},
		{plugin.Inline, "local", "stores its secrets in the agent container; use placement: sidecar"},
		{plugin.Sidecar, "kubernetes", ""},
		{plugin.Sidecar, "local", "the local backend runs plugin \"notify\" as inline"},
		{plugin.Service, "kubernetes", ""},
		{plugin.Service, "local", ""},
	} {
		cfg := pluginTestConfig(t)
		cfg.Runtime.Backend = tc.backend
		candidate := manifest
		candidate.Placement = tc.placement
		err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{candidate}, agent))
		if tc.want == "" {
			if err != nil {
				t.Fatalf("%s/%s: %v", tc.placement, tc.backend, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s/%s: err = %v, want %q", tc.placement, tc.backend, err, tc.want)
		}
	}
}

func TestAgentPluginImageAllowlist(t *testing.T) {
	cfg := pluginTestConfig(t)
	cfg.Agents.AllowedImages = []string{"ghcr.io/acme/*"}
	manifest := testPlugin("notify", plugin.Sidecar, "post")
	manifest.Image = "evil.example/notify:1"
	err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{manifest}, agentSelectingPlugins("writer", "notify")))
	if err == nil || !strings.Contains(err.Error(), `image "evil.example/notify:1" is not in agents.allowed_images`) {
		t.Fatalf("err = %v", err)
	}

	manifest.Image = "ghcr.io/acme/notify:1"
	if err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{manifest}, agentSelectingPlugins("writer", "notify"))); err != nil {
		t.Fatalf("allowed image: %v", err)
	}
}

func TestAgentPluginMCPServerRef(t *testing.T) {
	cfg := pluginTestConfig(t)
	cfg.MCP.Servers = []config.MCPServerConfig{
		{Name: "crm", Transport: "http", URL: "https://crm.test/mcp"},
		{Name: "local-tools", Transport: "stdio", Command: "tools"},
	}
	manifest := testPlugin("crm", plugin.Service, "find_account")
	manifest.Service = &plugin.ServiceSpec{MCPServer: "crm"}
	agent := agentSelectingPlugins("writer", "crm")
	if err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{manifest}, agent)); err != nil {
		t.Fatalf("http server: %v", err)
	}

	for _, tc := range []struct {
		server string
		want   string
	}{
		{"ghost", `"ghost", which is not defined`},
		{"local-tools", "which is not an http MCP server"},
	} {
		candidate := manifest
		candidate.Service = &plugin.ServiceSpec{MCPServer: tc.server}
		err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{candidate}, agent))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want %q", tc.server, err, tc.want)
		}
	}

	cfg.MCP.Servers[0].Scope = "agent:other"
	err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{manifest}, agent))
	if err == nil || !strings.Contains(err.Error(), `"crm", which is not visible to the agent`) {
		t.Fatalf("private server: %v", err)
	}
	cfg.MCP.Servers[0].Scope = "agent:writer"
	if err := validatePlugins(t, cfg, pluginTestBundle([]plugin.Manifest{manifest}, agent)); err != nil {
		t.Fatalf("owning agent: %v", err)
	}
}

func TestAgentPluginToolCollision(t *testing.T) {
	cfg := pluginTestConfig(t)
	bundle := pluginTestBundle(
		[]plugin.Manifest{
			testPlugin("a.b", plugin.Inline, "post"),
			testPlugin("a_b", plugin.Inline, "post"),
		},
		agentSelectingPlugins("writer", "a.b", "a_b"),
	)
	err := validatePlugins(t, cfg, bundle)
	if err == nil || !strings.Contains(err.Error(), `plugins "a.b" and "a_b" expose the same tool name "plugin_a_b_post"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestAgentInfoListsPlugins(t *testing.T) {
	cfg := pluginTestConfig(t)
	bundle := pluginTestBundle(
		[]plugin.Manifest{testPlugin("notify", plugin.Sidecar, "post")},
		agentSelectingPlugins("writer", "notify"),
	)
	m, err := New(cfg, bundle, nil, hub.New(1), journal.NewMemory(), nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, info := range m.Agents() {
		if info.Name != "writer" {
			continue
		}
		if len(info.Plugins) != 1 || info.Plugins[0] != "notify" {
			t.Fatalf("plugins = %v", info.Plugins)
		}
		return
	}
	t.Fatal("agent writer is missing")
}

// TestOneShotPrecedence covers the resolution order: an explicit create value
// wins over the agent, which wins over the default.
func TestOneShotPrecedence(t *testing.T) {
	tru, fls := true, false
	cases := []struct {
		name     string
		request  *bool
		agent    *bool
		expected bool
	}{
		{"default", nil, nil, false},
		{"agent on", nil, &tru, true},
		{"agent off", nil, &fls, false},
		{"request on, agent off", &tru, &fls, true},
		{"request off, agent on", &fls, &tru, false},
		{"request on, no agent", &tru, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveOneShot(tc.request, tc.agent); got != tc.expected {
				t.Fatalf("one shot = %v, want %v", got, tc.expected)
			}
		})
	}
}

// TestCreateResolvesOneShot checks the value reaches both the runtime config
// and the public session object, and that the agent's manifest supplies it
// when the request is silent.
func TestCreateResolvesOneShot(t *testing.T) {
	ctx := context.Background()
	m := testManager(t)
	m.runner = nopRunner{}
	enabled := true
	m.bundle = &project.Bundle{Agents: []agents.Agent{{
		Source:     "agents.yaml",
		Definition: agents.Definition{Name: "batch", OneShot: &enabled},
	}}}
	if err := m.loadAgents(); err != nil {
		t.Fatal(err)
	}

	inherited, err := m.Create(ctx, CreateOptions{Prompt: "hello", Agent: "batch"})
	if err != nil {
		t.Fatal(err)
	}
	if !inherited.OneShot {
		t.Fatalf("agent oneShot did not reach the session")
	}
	inst, ok := m.instance(inherited.ID)
	if !ok {
		t.Fatal("session is not registered")
	}
	if !inst.runtimeCfg.OneShot {
		t.Fatalf("runtime config one_shot = false, want true")
	}

	overridden, err := m.Create(ctx, CreateOptions{Prompt: "hello", Agent: "batch", OneShot: new(false)})
	if err != nil {
		t.Fatal(err)
	}
	if overridden.OneShot {
		t.Fatalf("request false did not override the agent")
	}
	inst, _ = m.instance(overridden.ID)
	if inst.runtimeCfg.OneShot {
		t.Fatalf("runtime config kept one_shot true after a request false")
	}

	plain, err := m.Create(ctx, CreateOptions{Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if plain.OneShot {
		t.Fatalf("default one_shot = true, want false")
	}
	inst, _ = m.instance(plain.ID)
	if inst.runtimeCfg.OneShot {
		t.Fatalf("default runtime one_shot = true")
	}
}
