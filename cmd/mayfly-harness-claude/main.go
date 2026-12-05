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
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"errors"

	"github.com/hayfever/mayfly/internal/harnesskit"
	"github.com/hayfever/mayfly/internal/model"
	"github.com/hayfever/mayfly/internal/platformclient"
	"github.com/hayfever/mayfly/internal/sessioncfg"
)

func main() {
	configPath := flag.String("config", os.Getenv("MAYFLY_CONFIG"), "path to session.json")
	binary := flag.String("claude", envOr("CLAUDE_BINARY", "claude"), "Claude Code executable")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfgPath := *configPath
	if cfgPath == "" {
		logger.Error("no session config path: set --config or MAYFLY_CONFIG")
		os.Exit(2)
	}
	cfg, err := harnesskit.LoadConfig(cfgPath)
	if err != nil {
		logger.Error("load session config", "error", err)
		os.Exit(2)
	}
	if err := harnesskit.Prepare(cfg); err != nil {
		logger.Error("prepare session directories", "error", err)
		os.Exit(2)
	}
	token := os.Getenv(sessioncfg.EnvToken)
	if token == "" {
		logger.Error("MAYFLY_SESSION_TOKEN is not set")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	client := platformclient.New(cfg.PlatformURL, cfg.SessionID, token)
	client.SetLogger(logger)
	events, err := harnesskit.OpenEventLog(cfg.ArtifactsDir + "/events.jsonl")
	if err != nil {
		logger.Error("open event log", "error", err)
		os.Exit(2)
	}
	defer func() { _ = events.Close() }()
	conv, err := harnesskit.OpenConversation(cfg.ArtifactsDir + "/conversation.jsonl")
	if err != nil {
		logger.Error("open conversation log", "error", err)
		os.Exit(2)
	}
	defer func() { _ = conv.Close() }()

	// The inbox carries a close request from the control plane (the web button,
	// POST /close, or a TTL expiry). Claude Code runs one prompt to completion,
	// so a close cancels the run and decides the close reason. The watcher
	// reports the reason and cancels; the run returns because its context is
	// done.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	closed := make(chan string, 1)
	go watchInbox(runCtx, client, closed, cancelRun, logger)

	runErr := run(runCtx, cfg, client, events, conv, *binary, logger)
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
		os.Exit(1)
	}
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

// run starts Claude Code with the session prompt and streams its events.
func run(ctx context.Context, cfg sessioncfg.Config, client *platformclient.Client, events *harnesskit.EventLog, conv *harnesskit.ConversationLog, binary string, logger *slog.Logger) error {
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

// emit posts one event and mirrors it to the local log. A failed post is logged
// and does not stop the harness: the tool call already happened, and the run
// continues so the bundle still records it.
func emit(ctx context.Context, client *platformclient.Client, events *harnesskit.EventLog, logger *slog.Logger, ev model.Event) {
	ev.Time = time.Now().UTC()
	if err := client.Emit(ctx, ev); err != nil {
		logger.Warn("post event", "type", ev.Type, "error", err)
	}
	_ = events.Write(ev)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
