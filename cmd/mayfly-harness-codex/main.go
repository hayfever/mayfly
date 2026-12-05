// Command mayfly-harness-codex is an alternate harness: it runs Codex as the
// agent loop and reports what it does to the Mayfly control plane.
//
// Codex reaches the model through the control plane's OpenAI Responses
// endpoint at POST /v1/responses, authenticated with the session token, so the
// call is charged against the session budget and the upstream model is the
// session's model. The adapter translates `codex exec --json` output into
// Mayfly thread events and exports the bundle when the run ends.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hayfever/mayfly/internal/harnesskit"
	"github.com/hayfever/mayfly/internal/llm"
	"github.com/hayfever/mayfly/internal/model"
	"github.com/hayfever/mayfly/internal/platformclient"
	"github.com/hayfever/mayfly/internal/sessioncfg"
)

func main() {
	os.Exit(runMain())
}

// runMain runs one session and returns the process exit code. It returns
// instead of calling os.Exit so a deferred cleanup always runs.
func runMain() int {
	configPath := flag.String("config", os.Getenv("MAYFLY_CONFIG"), "path to session.json")
	binary := flag.String("codex", envOr("CODEX_BINARY", "codex"), "Codex executable")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfgPath := *configPath
	if cfgPath == "" {
		logger.Error("no session config path: set --config or MAYFLY_CONFIG")
		return 2
	}
	cfg, err := harnesskit.LoadConfig(cfgPath)
	if err != nil {
		logger.Error("load session config", "error", err)
		return 2
	}
	if err := harnesskit.Prepare(cfg); err != nil {
		logger.Error("prepare session directories", "error", err)
		return 2
	}
	token := os.Getenv(sessioncfg.EnvToken)
	if token == "" {
		logger.Error("MAYFLY_SESSION_TOKEN is not set")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	client := platformclient.New(cfg.PlatformURL, cfg.SessionID, token)
	client.SetLogger(logger)
	events, err := harnesskit.OpenEventLog(cfg.ArtifactsDir + "/events.jsonl")
	if err != nil {
		logger.Error("open event log", "error", err)
		return 2
	}
	defer func() { _ = events.Close() }()
	conv, err := harnesskit.OpenConversation(cfg.ArtifactsDir + "/conversation.jsonl")
	if err != nil {
		logger.Error("open conversation log", "error", err)
		return 2
	}
	defer func() { _ = conv.Close() }()

	// The prompt is passed to `codex exec` on the command line, so it is not in
	// the stream Codex writes back. Record it first or the transcript starts at
	// the first assistant turn and the user request is missing from the bundle.
	if cfg.Prompt != "" {
		if err := conv.Append(llm.Message{Role: "user", Content: cfg.Prompt}); err != nil {
			logger.Warn("record prompt", "error", err)
		}
	}

	// Codex reads its provider, approval policy, and MCP servers from
	// $CODEX_HOME. The home is a private temp directory: its config carries the
	// control-plane URL and its stdio server entries, so it must never reach
	// the workspace or the exported bundle.
	codexHome, err := writeCodexHome(cfg)
	if err != nil {
		logger.Error("write codex home", "error", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(codexHome) }()

	// The inbox carries a close request from the control plane (the web button,
	// POST /close, or a TTL expiry). Codex runs one prompt to completion, so a
	// close cancels the run and decides the close reason.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	closed := make(chan string, 1)
	go watchInbox(runCtx, client, closed, cancelRun, logger)

	runErr := run(runCtx, cfg, client, events, conv, *binary, codexHome, logger)
	reason := "closed"
	select {
	case reason = <-closed:
		// A close request cancelled the child. A cancellation error is the
		// expected result of that, not a session failure.
		if runErr != nil && runCtx.Err() != nil {
			runErr = nil
		}
	default:
	}
	finalCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := harnesskit.Finalize(finalCtx, client, cfg, reason, runErr); err != nil {
		logger.Error("finalize session", "error", err)
		if runErr == nil {
			runErr = err
		}
	}
	if runErr != nil {
		logger.Error("session failed", "error", runErr)
		return 1
	}
	return 0
}

// watchInbox waits for a control close and reports its reason. Codex is a
// one-shot `exec` run, so a user message that arrives after the run started
// cannot change it; the control plane keeps that message durable for the next
// turn or a replacement runtime.
func watchInbox(ctx context.Context, client *platformclient.Client, closed chan<- string, cancel context.CancelFunc, logger *slog.Logger) {
	err := client.Inbox(ctx, 0, func(ev model.Event) {
		if ev.Type != model.EventControl {
			return
		}
		control, _ := model.DataAs[model.ControlData](ev.Data)
		if control.Action != "close" {
			return
		}
		reason := control.Reason
		if reason == "" {
			reason = "closed"
		}
		select {
		case closed <- reason:
		default:
		}
		// Cancel the run so the child stops now, not when its prompt finishes.
		cancel()
	}, nil)
	if err != nil && !errors.Is(err, context.Canceled) && ctx.Err() == nil {
		logger.Warn("inbox stream ended", "error", err)
	}
}

// writeCodexHome builds a private Codex home that points the provider at the
// control plane. It returns the directory; the caller removes it when the run
// ends. The directory is mode 0700 and the files inside are mode 0600, because
// the config names the control plane and the stdio MCP servers, and the
// instructions file can carry session context.
func writeCodexHome(cfg sessioncfg.Config) (string, error) {
	dir, err := os.MkdirTemp("", "mayfly-codex-*")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	config, err := codexConfigTOML(cfg)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := writePrivateFile(filepath.Join(dir, "config.toml"), config); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	// Codex reads the global instruction file from the Codex home. Writing the
	// composed prompt there gives a Codex session the same instructions the
	// built-in loop would, without changing the workspace.
	if err := writePrivateFile(filepath.Join(dir, "AGENTS.md"), harnesskit.SystemPrompt(cfg)); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// writePrivateFile writes one owner-only file, replacing any file at the path.
func writePrivateFile(path, content string) error {
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// codexConfigTOML builds the config Codex reads from $CODEX_HOME/config.toml.
// The provider points at the control plane's Responses endpoint and reads the
// session token from the environment, so the token is never written to disk. An
// HTTP MCP server is reached through the control plane's per-session MCP proxy,
// so Codex never dials the upstream and never holds its credentials. A stdio
// server is started by Codex inside the session from its configured command.
func codexConfigTOML(cfg sessioncfg.Config) (string, error) {
	var b strings.Builder
	b.WriteString("# Generated by mayfly-harness-codex for one session.\n")
	fmt.Fprintf(&b, "model = %s\n", tomlString(cfg.Model))
	b.WriteString("model_provider = \"mayfly\"\n")
	fmt.Fprintf(&b, "approval_policy = %s\n", tomlString(codexApprovalPolicy(cfg)))
	if sandbox, ok := codexSandboxSetting(cfg); ok {
		fmt.Fprintf(&b, "sandbox_mode = %s\n", tomlString(sandbox))
	}
	b.WriteString("\n[model_providers.mayfly]\n")
	b.WriteString("name = \"Mayfly\"\n")
	fmt.Fprintf(&b, "base_url = %s\n", tomlString(strings.TrimRight(cfg.PlatformURL, "/")+"/v1"))
	b.WriteString("wire_api = \"responses\"\n")
	fmt.Fprintf(&b, "env_key = %s\n", tomlString(sessioncfg.EnvToken))

	for _, server := range cfg.MCPServers {
		if !validTomlTableKey(server.Name) {
			return "", fmt.Errorf("mcp server name %q is not a valid config table name", server.Name)
		}
		b.WriteString("\n[mcp_servers.")
		b.WriteString(server.Name)
		b.WriteString("]\n")
		switch server.Transport {
		case "http":
			fmt.Fprintf(&b, "url = %s\n", tomlString(strings.TrimRight(cfg.PlatformURL, "/")+"/internal/v1/mcp/"+server.Name))
			fmt.Fprintf(&b, "bearer_token_env_var = %s\n", tomlString(sessioncfg.EnvToken))
		case "stdio":
			fmt.Fprintf(&b, "command = %s\n", tomlString(server.Command))
			if len(server.Args) > 0 {
				b.WriteString("args = [")
				for i, arg := range server.Args {
					if i > 0 {
						b.WriteString(", ")
					}
					b.WriteString(tomlString(arg))
				}
				b.WriteString("]\n")
			}
			if len(server.Env) > 0 {
				b.WriteString("env = {")
				first := true
				for _, key := range sortedKeys(server.Env) {
					if !first {
						b.WriteString(", ")
					}
					first = false
					fmt.Fprintf(&b, "%s = %s", tomlString(key), tomlString(server.Env[key]))
				}
				b.WriteString("}\n")
			}
		default:
			return "", fmt.Errorf("mcp server %q: unsupported transport %q", server.Name, server.Transport)
		}
	}
	return b.String(), nil
}

// codexApprovalPolicy returns the approval policy for the run. The manifest may
// set one; otherwise the run is non-interactive and nobody can answer a
// prompt, so it never asks.
func codexApprovalPolicy(cfg sessioncfg.Config) string {
	if value, ok := cfg.AgentConfig["approvalPolicy"].(string); ok && value != "" {
		return value
	}
	return "never"
}

// codexSandboxSetting returns the sandbox mode for the run. A manifest value
// wins. Without one, a session that may not run shell commands gets a
// read-only sandbox, so Codex cannot execute one through its own tool.
func codexSandboxSetting(cfg sessioncfg.Config) (string, bool) {
	if value, ok := cfg.AgentConfig["sandbox"].(string); ok && value != "" {
		return value, true
	}
	if !cfg.AllowShell {
		return "read-only", true
	}
	return "", false
}

// codexArgs builds the `codex exec` argument list. The prompt is one argument,
// so a shell never parses it. The system instructions are in the Codex home's
// AGENTS.md, which Codex loads as its global instruction file.
func codexArgs(cfg sessioncfg.Config, prompt string) []string {
	args := []string{"exec", "--json", "--skip-git-repo-check"}
	if sandbox, ok := codexSandboxSetting(cfg); ok {
		args = append(args, "--sandbox", sandbox)
	}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	args = append(args, prompt)
	return args
}

// tomlString encodes one value as a TOML basic string. The encoder follows
// JSON, whose escapes are a subset of the TOML basic-string escapes.
func tomlString(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// validTomlTableKey reports whether name can follow a dotted table prefix
// unquoted: an ASCII letter or underscore, then letters, digits, underscores,
// or dashes.
func validTomlTableKey(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case i > 0 && (r >= '0' && r <= '9' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// sortedKeys returns map keys in a stable order.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// run starts Codex with the session prompt and streams its events.
func run(ctx context.Context, cfg sessioncfg.Config, client *platformclient.Client, events *harnesskit.EventLog, conv *harnesskit.ConversationLog, binary, codexHome string, logger *slog.Logger) error {
	cmd := exec.CommandContext(ctx, binary, codexArgs(cfg, cfg.Prompt)...)
	cmd.Dir = cfg.WorkspaceDir
	// Own process group so a cancellation kills the CLI and every process it
	// started. Without this a shell grandchild keeps the output pipe open and
	// the read below blocks past the control plane's close grace.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = append(os.Environ(),
		"CODEX_HOME="+codexHome,
		sessioncfg.EnvToken+"="+os.Getenv(sessioncfg.EnvToken),
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("codex stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("codex stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start codex: %w", err)
	}
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			logger.Warn("codex", "stderr", sc.Text())
		}
	}()
	harnesskit.ReadCodexEvents(ctx, stdout, client, events, conv, logger)
	if err := cmd.Wait(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("codex exited: %w", err)
	}
	return nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
