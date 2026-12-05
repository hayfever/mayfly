// Command mayfly-harness-claude is an alternate harness: it runs Claude Code
// as the agent loop and reports what it does to the Mayfly control plane.
//
// Claude Code reaches the model through the control plane's Anthropic Messages
// endpoint at POST /v1/messages, authenticated with the session token, so the
// call is charged against the session budget and the upstream model is the
// session's model. The adapter translates Claude Code's stream-json output into
// Mayfly thread events and exports the bundle when the run ends.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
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
	binary := flag.String("claude", envOr("CLAUDE_BINARY", "claude"), "Claude Code executable")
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

	// Claude Code receives the prompt as its -p argument, so it is not in the
	// stream it writes back. Record it first or the transcript starts at the
	// first assistant turn and the user request is missing from the bundle.
	if cfg.Prompt != "" {
		if err := conv.Append(llm.Message{Role: "user", Content: cfg.Prompt}); err != nil {
			logger.Warn("record prompt", "error", err)
		}
	}

	// Claude Code reads its MCP servers from a JSON file. The file holds the
	// session token in an Authorization header, so it lives in the temp
	// directory and is removed when the run ends; it must never reach the
	// workspace or the exported bundle.
	mcpConfigPath := ""
	if len(cfg.MCPServers) > 0 {
		mcpConfigPath, err = writeMCPConfig(cfg, token)
		if err != nil {
			logger.Error("write mcp config", "error", err)
			return 2
		}
		defer func() { _ = os.Remove(mcpConfigPath) }()
	}

	// The inbox carries a close request from the control plane (the web button,
	// POST /close, or a TTL expiry). Claude Code runs one prompt to completion,
	// so a close cancels the run and decides the close reason. The watcher
	// reports the reason and cancels; the run returns because its context is
	// done.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	closed := make(chan string, 1)
	go watchInbox(runCtx, client, closed, cancelRun, logger)

	runErr := run(runCtx, cfg, client, events, conv, *binary, mcpConfigPath, logger)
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

// watchInbox waits for a control close and reports its reason. Claude Code is a
// one-shot `-p` run, so a user message that arrives after the run started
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

// mcpServerConfig is one entry of Claude Code's --mcp-config document. The
// fields not used by a transport stay empty and are omitted.
type mcpServerConfig struct {
	Type    string            `json:"type"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// mcpConfigDocument builds the JSON Claude Code reads from --mcp-config. An
// HTTP server is reached through the control plane's per-session MCP proxy, so
// Claude Code never dials the upstream and never holds its credentials. A stdio
// server is started by Claude Code inside the session from its configured
// command.
func mcpConfigDocument(cfg sessioncfg.Config, token string) ([]byte, error) {
	servers := make(map[string]mcpServerConfig, len(cfg.MCPServers))
	for _, s := range cfg.MCPServers {
		switch s.Transport {
		case "http":
			servers[s.Name] = mcpServerConfig{
				Type: "http",
				URL:  strings.TrimRight(cfg.PlatformURL, "/") + "/internal/v1/mcp/" + s.Name,
				Headers: map[string]string{
					"Authorization": "Bearer " + token,
				},
			}
		case "stdio":
			servers[s.Name] = mcpServerConfig{
				Type:    "stdio",
				Command: s.Command,
				Args:    s.Args,
				Env:     s.Env,
			}
		}
	}
	return json.Marshal(map[string]any{"mcpServers": servers})
}

// writeMCPConfig writes the --mcp-config document to a private file in the
// temp directory and returns its path. The document carries the session token,
// so the file is mode 0600 and never placed in the workspace or the artifacts
// directory that the bundle exports.
func writeMCPConfig(cfg sessioncfg.Config, token string) (string, error) {
	doc, err := mcpConfigDocument(cfg, token)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(os.TempDir(), "mayfly-mcp-*.json")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if _, err := f.Write(doc); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// run starts Claude Code with the session prompt and streams its events.
func run(ctx context.Context, cfg sessioncfg.Config, client *platformclient.Client, events *harnesskit.EventLog, conv *harnesskit.ConversationLog, binary, mcpConfigPath string, logger *slog.Logger) error {
	// The composed system prompt carries the agent persona, the runtime facts,
	// and every selected skill body. Reuse the built-in loop's builder so a
	// Claude session sees the same instructions it would.
	args := []string{
		"-p", cfg.Prompt,
		"--output-format", "stream-json",
		"--verbose",
		"--system-prompt", harnesskit.SystemPrompt(cfg),
	}
	if perms, _ := cfg.AgentConfig["permissionMode"].(string); perms != "" {
		args = append(args, "--permission-mode", perms)
	}
	if model, _ := cfg.AgentConfig["model"].(string); model != "" {
		args = append(args, "--model", model)
	}
	if mcpConfigPath != "" {
		args = append(args, "--mcp-config", mcpConfigPath)
	}
	// The manifest decides whether the session may run shell commands. The
	// gateway enforces it for its own tool; Claude Code's built-in Bash tool
	// bypasses the gateway, so deny it here when the manifest does.
	if !cfg.AllowShell {
		args = append(args, "--disallowedTools", "Bash")
	}
	cmd := exec.CommandContext(ctx, binary, args...)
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
		"ANTHROPIC_BASE_URL="+cfg.PlatformURL,
		"ANTHROPIC_AUTH_TOKEN="+os.Getenv(sessioncfg.EnvToken),
		// The control plane is the only network destination the session may
		// reach besides its granted tools. Telemetry would be an egress path
		// the NetworkPolicy does not allow and the ledger does not see.
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"MAYFLY_SESSION_TOKEN="+os.Getenv(sessioncfg.EnvToken),
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("claude stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("claude stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start claude: %w", err)
	}
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			logger.Warn("claude", "stderr", sc.Text())
		}
	}()
	harnesskit.ReadClaudeEvents(ctx, stdout, client, events, conv, logger)
	if err := cmd.Wait(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("claude exited: %w", err)
	}
	return nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
