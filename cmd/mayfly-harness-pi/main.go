// Command mayfly-harness-pi is an alternate harness: it runs Pi as the agent
// loop and reports what it does to the Mayfly control plane.
//
// Pi speaks the OpenAI chat-completions API. The adapter points a private
// models.json provider at the control plane's broker (session.json
// llm_base_url), authenticated with the session token, so every call is charged
// against the session budget and the upstream model is the session's model. The
// adapter translates Pi's `--mode json` output into Mayfly thread events and
// exports the bundle when the run ends.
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
	"path/filepath"
	"syscall"
	"time"

	"github.com/hayfever/mayfly/internal/harnesskit"
	"github.com/hayfever/mayfly/internal/llm"
	"github.com/hayfever/mayfly/internal/model"
	"github.com/hayfever/mayfly/internal/platformclient"
	"github.com/hayfever/mayfly/internal/sessioncfg"
)

// piProviderName is the provider ID the generated models.json declares. Pi
// resolves --provider against it, and an ID that is not built in adds a
// provider from the file.
const piProviderName = "mayfly"

// piTools is the built-in tool allowlist the adapter passes to Pi. Pi's own
// defaults include bash, so the list is explicit: a session that may not run
// shell commands must not receive the tool.
const piTools = "read,grep,find,ls,edit,write"

func main() {
	os.Exit(runMain())
}

// runMain runs one session and returns the process exit code. It returns
// instead of calling os.Exit so a deferred cleanup always runs.
func runMain() int {
	configPath := flag.String("config", os.Getenv("MAYFLY_CONFIG"), "path to session.json")
	binary := flag.String("pi", envOr("PI_BINARY", "pi"), "Pi executable")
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

	// Pi receives the prompt as its positional argument, so it is not in the
	// stream it writes back. Record it first or the transcript starts at the
	// first assistant turn and the user request is missing from the bundle.
	if cfg.Prompt != "" {
		if err := conv.Append(llm.Message{Role: "user", Content: cfg.Prompt}); err != nil {
			logger.Warn("record prompt", "error", err)
		}
	}

	// Pi reads its provider configuration from $PI_CODING_AGENT_DIR/models.json.
	// The directory is a private temp directory: it must never reach the
	// workspace or the exported bundle.
	agentDir, err := writePiAgentDir(cfg)
	if err != nil {
		logger.Error("write pi agent dir", "error", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(agentDir) }()

	// The inbox carries a close request from the control plane (the web button,
	// POST /close, or a TTL expiry). Pi runs one prompt to completion, so a close
	// cancels the run and decides the close reason.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	closed := make(chan string, 1)
	go watchInbox(runCtx, client, closed, cancelRun, logger)

	runErr := run(runCtx, cfg, client, events, conv, *binary, agentDir, logger)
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

// watchInbox waits for a control close and reports its reason. Pi is a one-shot
// `--mode json` run, so a user message that arrives after the run started cannot
// change it; the control plane keeps that message durable for the next turn or
// a replacement runtime.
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

// piModelsDocument is the models.json Pi reads from the agent directory. A
// provider that is not built in needs baseUrl, api, and apiKey; each model entry
// adds one model Pi can select by ID.
type piModelsDocument struct {
	Providers map[string]piProvider `json:"providers"`
}

type piProvider struct {
	BaseURL string    `json:"baseUrl"`
	API     string    `json:"api"`
	APIKey  string    `json:"apiKey"`
	Models  []piModel `json:"models"`
}

type piModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// piModels builds the document that points provider "mayfly" at the session's
// broker. The apiKey names the environment variable Pi resolves at request
// time, so the token is never written to disk.
func piModels(cfg sessioncfg.Config) piModelsDocument {
	return piModelsDocument{Providers: map[string]piProvider{
		piProviderName: {
			BaseURL: cfg.LLMBaseURL,
			API:     "openai-completions",
			APIKey:  sessioncfg.EnvToken,
			Models:  []piModel{{ID: cfg.Model, Name: cfg.Model}},
		},
	}}
}

// writePiAgentDir creates a private agent directory holding models.json and
// returns its path. The directory is mode 0700 and the file mode 0600.
func writePiAgentDir(cfg sessioncfg.Config) (string, error) {
	dir, err := os.MkdirTemp("", "mayfly-pi-*")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	doc, err := json.MarshalIndent(piModels(cfg), "", "  ")
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	path := filepath.Join(dir, "models.json")
	if err := os.WriteFile(path, doc, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// piArgs builds the Pi invocation. The provider and model select the generated
// entry; the composed system prompt carries the agent persona, runtime facts,
// and every skill body, so a Pi session sees the same instructions the built-in
// loop would.
func piArgs(cfg sessioncfg.Config) []string {
	args := []string{
		"--provider", piProviderName,
		"--model", cfg.Model,
		"--mode", "json",
		"--system-prompt", harnesskit.SystemPrompt(cfg),
		"--no-session",
		"--tools", piToolList(cfg),
	}
	if level, _ := cfg.AgentConfig["thinking"].(string); level != "" {
		args = append(args, "--thinking", level)
	}
	// The prompt goes last so option parsing cannot swallow it.
	return append(args, cfg.Prompt)
}

// piToolList is the explicit tool allowlist. The manifest decides whether the
// session may run shell commands; Pi's bash tool runs inside the container and
// does not pass through the tool gateway, so it is left out when the manifest
// denies shell access.
func piToolList(cfg sessioncfg.Config) string {
	if cfg.AllowShell {
		return piTools + ",bash"
	}
	return piTools
}

// run starts Pi with the session prompt and streams its events.
func run(ctx context.Context, cfg sessioncfg.Config, client *platformclient.Client, events *harnesskit.EventLog, conv *harnesskit.ConversationLog, binary, agentDir string, logger *slog.Logger) error {
	cmd := exec.CommandContext(ctx, binary, piArgs(cfg)...)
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
		"PI_CODING_AGENT_DIR="+agentDir,
		sessioncfg.EnvToken+"="+os.Getenv(sessioncfg.EnvToken),
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("pi stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("pi stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start pi: %w", err)
	}
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			logger.Warn("pi", "stderr", sc.Text())
		}
	}()
	harnesskit.ReadPiEvents(ctx, stdout, client, events, conv, logger)
	if err := cmd.Wait(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("pi exited: %w", err)
	}
	return nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
