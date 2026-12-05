// Package harnesskit holds the parts of runtime protocol 1 that an alternate
// harness needs but the built-in loop already implements: exporting the
// session bundle and reporting finalize. A harness that keeps its own agent
// loop still has to produce the same durable output, so the code lives here
// once instead of in every adapter.
package harnesskit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hayfever/mayfly/internal/bundle"
	"github.com/hayfever/mayfly/internal/model"
	"github.com/hayfever/mayfly/internal/platformclient"
	"github.com/hayfever/mayfly/internal/sessioncfg"
	"github.com/hayfever/mayfly/internal/version"
)

// Finalize builds the session bundle from the artifacts directory and the
// workspace, uploads it, and reports terminal status. It mirrors the built-in
// runtime's export so a bundle from an alternate harness has the same members:
// session.json, events.jsonl, conversation.jsonl, traces.jsonl when present,
// and the workspace under files/.
//
// reason is the close reason the control plane reports, and runErr marks the
// session failed. A nil runErr reports completed.
func Finalize(ctx context.Context, client *platformclient.Client, cfg sessioncfg.Config, reason string, runErr error) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	if reason == "" {
		reason = "closed"
	}
	status := "completed"
	if runErr != nil {
		status = "failed"
	}
	manifest := bundle.Manifest{
		Version:      1,
		SessionID:    cfg.SessionID,
		Title:        cfg.Title,
		Agent:        cfg.Agent,
		Harness:      cfg.Harness,
		Model:        cfg.Model,
		Status:       status,
		Reason:       reason,
		CreatedAt:    cfg.CreatedAt,
		FinishedAt:   time.Now().UTC(),
		AgentVersion: version.Version,
		Partial:      runErr != nil,
	}
	for _, s := range cfg.Skills {
		manifest.Skills = append(manifest.Skills, s.Name)
	}
	for _, s := range cfg.MCPServers {
		manifest.MCPServers = append(manifest.MCPServers, s.Name)
	}
	for _, p := range cfg.Plugins {
		manifest.Plugins = append(manifest.Plugins, p.Name)
	}

	cfgJSON, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return reportFailure(ctx, client, "encode session config: "+err.Error(), err)
	}

	finalPath := filepath.Join(cfg.ArtifactsDir, "bundle.tar.gz")
	tmpPath := finalPath + ".tmp"
	f, err := os.Create(tmpPath)
	if err != nil {
		return reportFailure(ctx, client, "create bundle: "+err.Error(), err)
	}
	hasher := sha256.New()
	bw := bundle.New(io.MultiWriter(f, hasher), manifest, cfg.ArtifactMaxBytes)

	addErr := func() error {
		if err := bw.AddBytes("session.json", cfgJSON); err != nil {
			return err
		}
		for _, name := range []string{"events.jsonl", "conversation.jsonl", "traces.jsonl"} {
			data, err := readFileIfExists(filepath.Join(cfg.ArtifactsDir, name))
			if err != nil {
				return err
			}
			if data == nil {
				continue
			}
			if err := bw.AddBytes(name, data); err != nil {
				return err
			}
		}
		return bw.AddDir("files", cfg.WorkspaceDir)
	}()
	if addErr != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return reportFailure(ctx, client, "build bundle: "+addErr.Error(), runErr)
	}
	if err := bw.Close(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return reportFailure(ctx, client, "close bundle: "+err.Error(), runErr)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return reportFailure(ctx, client, "sync bundle: "+err.Error(), runErr)
	}
	if err := f.Close(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return reportFailure(ctx, client, "close bundle file: "+err.Error(), runErr)
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return reportFailure(ctx, client, "stat bundle: "+err.Error(), runErr)
	}
	if cfg.ArtifactMaxBytes > 0 && info.Size() > cfg.ArtifactMaxBytes {
		_ = os.Remove(tmpPath)
		return reportFailure(ctx, client, fmt.Sprintf("bundle size %d exceeds limit %d", info.Size(), cfg.ArtifactMaxBytes), runErr)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return reportFailure(ctx, client, "publish bundle: "+err.Error(), runErr)
	}

	digest := hex.EncodeToString(hasher.Sum(nil))
	artifact, err := client.UploadArtifact(ctx, finalPath, digest, info.Size(), runErr != nil)
	if err != nil {
		return reportFailure(ctx, client, "upload artifact: "+err.Error(), runErr)
	}
	// The artifact event is informational. A failed post must not skip the
	// finalize: the bundle is already stored, and a session that never reports
	// terminal status gets a fallback partial bundle after the grace period.
	// The built-in runtime logs and continues for the same reason.
	_ = client.Emit(ctx, model.Event{
		Type:  model.EventArtifact,
		Actor: "harness",
		Text:  "Artifact exported.",
		Data: model.ArtifactData{
			Key:    artifact.Key,
			URI:    artifact.URI,
			Size:   artifact.Size,
			SHA256: artifact.SHA256,
		},
	})
	finalStatus := model.StatusCompleted
	errMsg := ""
	if runErr != nil {
		finalStatus = model.StatusFailed
		errMsg = runErr.Error()
	}
	return client.Finalize(ctx, finalStatus, status, errMsg)
}

// reportFailure records why the export failed and reports the session failed.
// The returned error is the original cause so the harness exits non-zero.
func reportFailure(ctx context.Context, client *platformclient.Client, message string, cause error) error {
	_ = client.Emit(ctx, model.Event{
		Type:  model.EventError,
		Actor: "harness",
		Text:  "Artifact export failed: " + message,
	})
	_ = client.Finalize(ctx, model.StatusFailed, "failed", message)
	if cause != nil {
		return fmt.Errorf("%s: %w", message, cause)
	}
	return fmt.Errorf("%s", message)
}

func readFileIfExists(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return data, nil
}

// Prepare creates the workspace and artifact directories. The control plane
// mounts them, but a mount that is not created yet, and a local run with a
// fresh state directory, both need them before the harness opens its event log
// or the bundle. The built-in runtime creates them in agent.New for the same
// reason.
func Prepare(cfg sessioncfg.Config) error {
	for _, dir := range []string{cfg.WorkspaceDir, cfg.ArtifactsDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	return nil
}

// LoadConfig reads and validates the session config the control plane mounted.
func LoadConfig(path string) (sessioncfg.Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return sessioncfg.Config{}, fmt.Errorf("read session config: %w", err)
	}
	var cfg sessioncfg.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return sessioncfg.Config{}, fmt.Errorf("parse session config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return sessioncfg.Config{}, err
	}
	return cfg, nil
}

// EventLog appends thread events to a local JSONL file so Finalize includes
// them in the bundle. A harness posts its events to the control plane through
// the client and mirrors them here.
type EventLog struct {
	file *os.File
}

// OpenEventLog opens or creates the local event log.
func OpenEventLog(path string) (*EventLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return nil, err
	}
	return &EventLog{file: f}, nil
}

// Write records one event.
func (l *EventLog) Write(ev model.Event) error {
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = l.file.Write(append(line, '\n'))
	return err
}

// Close flushes and closes the log.
func (l *EventLog) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	return l.file.Close()
}
