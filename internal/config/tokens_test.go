package config

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recordingHandler keeps the slog records written during a test: the count
// and the message with every attribute. Tests assert that no record contains
// a secret.
type recordingHandler struct {
	count int
	text  strings.Builder
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.count++
	h.text.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		h.text.WriteByte(' ')
		h.text.WriteString(a.Key)
		h.text.WriteByte('=')
		h.text.WriteString(a.Value.String())
		return true
	})
	h.text.WriteByte('\n')
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

// captureSlog replaces the default logger and restores it when the test ends.
func captureSlog(t *testing.T) *recordingHandler {
	t.Helper()
	h, restore := captureSlogHandler()
	t.Cleanup(restore)
	return h
}

// captureSlogHandler replaces the default logger and returns the handler and
// the function that restores the previous logger.
func captureSlogHandler() (*recordingHandler, func()) {
	prev := slog.Default()
	h := &recordingHandler{}
	slog.SetDefault(slog.New(h))
	return h, func() { slog.SetDefault(prev) }
}

func loadTokenConfig(t *testing.T, raw string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestLegacyTokenBecomesDefaultAdminToken(t *testing.T) {
	cfg := Default()
	cfg.AdminToken = "legacy-secret"
	tokens := cfg.APITokens()
	if len(tokens) != 1 {
		t.Fatalf("tokens = %d, want 1", len(tokens))
	}
	if tokens[0].Name != DefaultTokenName {
		t.Fatalf("name = %q, want %q", tokens[0].Name, DefaultTokenName)
	}
	if tokens[0].Secret != "legacy-secret" {
		t.Fatalf("secret was not taken from the legacy token")
	}
	for _, scope := range apiScopes {
		if !tokens[0].HasScope(scope) {
			t.Fatalf("default token does not grant %s", scope)
		}
	}
}

func TestNoTokenResolvesToEmptySet(t *testing.T) {
	cfg := Default()
	if got := cfg.APITokens(); got != nil {
		t.Fatalf("tokens = %+v, want nil", got)
	}
}

func TestLoadNamedTokens(t *testing.T) {
	ciSecret := strings.Repeat("c", MinTokenSecretLength)
	readSecret := strings.Repeat("r", MinTokenSecretLength)
	t.Setenv("MAYFLY_CI_TOKEN", ciSecret)
	t.Setenv("MAYFLY_READ_TOKEN", readSecret)
	cfg, err := loadTokenConfig(t, `
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
server:
  tokens:
    - name: ci
      scopes: [sessions:read, sessions:write]
      secret_env: MAYFLY_CI_TOKEN
      expires_at: "2030-01-02T03:04:05Z"
    - name: reader
      scopes: [sessions:read]
      secret_env: MAYFLY_READ_TOKEN
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tokens := cfg.APITokens()
	if len(tokens) != 2 {
		t.Fatalf("tokens = %d, want 2", len(tokens))
	}
	if tokens[0].Name != "ci" || tokens[0].Secret != ciSecret {
		t.Fatalf("first token = %+v", tokens[0])
	}
	if tokens[0].ExpiresAt == nil || !tokens[0].ExpiresAt.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("expires_at = %v", tokens[0].ExpiresAt)
	}
	if tokens[1].ExpiresAt != nil {
		t.Fatalf("token without expires_at has an expiry: %v", tokens[1].ExpiresAt)
	}
	if !tokens[0].HasScope(ScopeSessionsWrite) || tokens[1].HasScope(ScopeSessionsWrite) {
		t.Fatalf("scopes were not loaded: %+v", tokens)
	}
}

func TestNamedTokensReplaceTokenEnv(t *testing.T) {
	t.Setenv("MAYFLY_API_TOKEN", strings.Repeat("l", MinTokenSecretLength))
	t.Setenv("MAYFLY_CI_TOKEN", strings.Repeat("c", MinTokenSecretLength))
	cfg, err := loadTokenConfig(t, `
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
server:
  tokens:
    - name: ci
      scopes: [queue:read]
      secret_env: MAYFLY_CI_TOKEN
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AdminToken != "" {
		t.Fatalf("legacy token was resolved even though server.tokens is set: %q", cfg.AdminToken)
	}
	tokens := cfg.APITokens()
	if len(tokens) != 1 || tokens[0].Name != "ci" {
		t.Fatalf("tokens = %+v", tokens)
	}
}

func TestLoadWarnsWhenTokenEnvSuppliesToken(t *testing.T) {
	secret := strings.Repeat("e", MinTokenSecretLength)
	cases := []struct {
		name string
		env  string
		raw  string
	}{
		{
			name: "explicit token_env",
			env:  "MAYFLY_TEST_ADMIN_TOKEN",
			raw: `
version: 1
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
server:
  token_env: MAYFLY_TEST_ADMIN_TOKEN
`,
		},
		{
			name: "default token_env",
			env:  "MAYFLY_API_TOKEN",
			raw: `
version: 1
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.env, secret)
			h := captureSlog(t)
			cfg, err := loadTokenConfig(t, tc.raw)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			tokens := cfg.APITokens()
			if len(tokens) != 1 {
				t.Fatalf("tokens = %+v, want one default token", tokens)
			}
			if tokens[0].Name != DefaultTokenName || tokens[0].Secret != secret {
				t.Fatalf("token = %+v, want the token_env secret under %q", tokens[0], DefaultTokenName)
			}
			if !tokens[0].HasScope(ScopeAdmin) {
				t.Fatalf("default token does not grant %s", ScopeAdmin)
			}
			if h.count != 1 {
				t.Fatalf("logged %d records, want one deprecation warning: %s", h.count, h.text.String())
			}
			text := h.text.String()
			for _, want := range []string{"server.token_env", "server.tokens"} {
				if !strings.Contains(text, want) {
					t.Fatalf("warning does not name %q: %s", want, text)
				}
			}
			if strings.Contains(text, secret) {
				t.Fatalf("warning contains the token secret: %s", text)
			}
		})
	}
}

func TestLoadDoesNotWarnWhenNamedTokensReplaceTokenEnv(t *testing.T) {
	adminSecret := strings.Repeat("l", MinTokenSecretLength)
	ciSecret := strings.Repeat("c", MinTokenSecretLength)
	t.Setenv("MAYFLY_API_TOKEN", adminSecret)
	t.Setenv("MAYFLY_CI_TOKEN", ciSecret)
	h := captureSlog(t)
	cfg, err := loadTokenConfig(t, `
version: 1
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
server:
  tokens:
    - {name: ci, scopes: [queue:read], secret_env: MAYFLY_CI_TOKEN}
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AdminToken != "" {
		t.Fatalf("AdminToken = %q, want empty when server.tokens is set", cfg.AdminToken)
	}
	tokens := cfg.APITokens()
	if len(tokens) != 1 || tokens[0].Name != "ci" || tokens[0].Secret != ciSecret {
		t.Fatalf("tokens = %+v, want the named list", tokens)
	}
	if h.count != 0 || strings.Contains(h.text.String(), "server.token_env") {
		t.Fatalf("logged a token_env warning while server.tokens replaced it: %s", h.text.String())
	}
}

func TestLoadWithoutTokenWarnsNothing(t *testing.T) {
	t.Setenv("MAYFLY_API_TOKEN", "")
	h := captureSlog(t)
	cfg, err := loadTokenConfig(t, `
version: 1
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AdminToken != "" || cfg.APITokens() != nil {
		t.Fatalf("token resolved without a secret: AdminToken=%q tokens=%+v", cfg.AdminToken, cfg.APITokens())
	}
	if h.count != 0 {
		t.Fatalf("logged %d records without a token source: %s", h.count, h.text.String())
	}
}

func TestLoadRejectsBadTokenConfig(t *testing.T) {
	t.Setenv("MAYFLY_CI_TOKEN", strings.Repeat("c", MinTokenSecretLength))
	t.Setenv("MAYFLY_OTHER_TOKEN", strings.Repeat("o", MinTokenSecretLength))
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "duplicate name",
			raw: `
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
server:
  tokens:
    - {name: ci, scopes: [queue:read], secret_env: MAYFLY_CI_TOKEN}
    - {name: ci, scopes: [queue:write], secret_env: MAYFLY_OTHER_TOKEN}
`,
			want: "duplicate token name",
		},
		{
			name: "unknown scope",
			raw: `
server:
  tokens:
    - {name: ci, scopes: [queue:destroy], secret_env: MAYFLY_CI_TOKEN}
`,
			want: "unknown scope",
		},
		{
			name: "no scopes",
			raw: `
server:
  tokens:
    - {name: ci, scopes: [], secret_env: MAYFLY_CI_TOKEN}
`,
			want: "scopes must name at least one",
		},
		{
			name: "no secret env",
			raw: `
server:
  tokens:
    - {name: ci, scopes: [queue:read]}
`,
			want: "secret_env is required",
		},
		{
			name: "shared secret env",
			raw: `
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
server:
  tokens:
    - {name: ci, scopes: [queue:read], secret_env: MAYFLY_CI_TOKEN}
    - {name: other, scopes: [queue:write], secret_env: MAYFLY_CI_TOKEN}
`,
			want: "already used by another token",
		},
		{
			name: "unset secret env",
			raw: `
server:
  tokens:
    - {name: ci, scopes: [queue:read], secret_env: MAYFLY_MISSING_TOKEN}
`,
			want: "MAYFLY_MISSING_TOKEN is not set",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadTokenConfig(t, tc.raw); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoadRejectsShortTokenSecret(t *testing.T) {
	const short = "short-token-value"
	t.Setenv("MAYFLY_CI_TOKEN", short)
	_, err := loadTokenConfig(t, `
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
server:
  tokens:
    - {name: ci, scopes: [queue:read], secret_env: MAYFLY_CI_TOKEN}
`)
	if err == nil {
		t.Fatal("Load accepted a short token secret")
	}
	if !strings.Contains(err.Error(), "at least 32") {
		t.Fatalf("error = %v, want a minimum-length message", err)
	}
	if strings.Contains(err.Error(), short) {
		t.Fatalf("error contains the token secret: %v", err)
	}
}

func TestLoadRejectsShortAdminTokenSecret(t *testing.T) {
	const short = "short-admin-value"
	t.Setenv("MAYFLY_API_TOKEN", short)
	h := captureSlog(t)
	_, err := loadTokenConfig(t, `
version: 1
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
server:
  token_env: MAYFLY_API_TOKEN
`)
	if err == nil {
		t.Fatal("Load accepted a short admin token secret")
	}
	if !strings.Contains(err.Error(), "at least 32") {
		t.Fatalf("error = %v, want a minimum-length message", err)
	}
	if strings.Contains(err.Error(), short) {
		t.Fatalf("error contains the token secret: %v", err)
	}
	if h.count != 0 || strings.Contains(h.text.String(), short) {
		t.Fatalf("logged a record for a rejected token source: %s", h.text.String())
	}
}

func TestLoadAcceptsMinimumLengthTokenSecret(t *testing.T) {
	secret := strings.Repeat("s", 32)
	t.Setenv("MAYFLY_CI_TOKEN", secret)
	cfg, err := loadTokenConfig(t, `
runtime:
  image: example/agent:1
llm:
  base_url: http://localhost:4000/v1
  model: gpt-4.1-mini
server:
  tokens:
    - {name: ci, scopes: [queue:read], secret_env: MAYFLY_CI_TOKEN}
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tokens := cfg.APITokens()
	if len(tokens) != 1 || tokens[0].Secret != secret {
		t.Fatalf("tokens = %+v", tokens)
	}
}

func TestAPITokenScopeAndExpiry(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Minute)
	future := now.Add(time.Minute)
	token := APITokenConfig{Name: "ci", Scopes: []string{ScopeQueueRead}}
	if !token.HasScope(ScopeQueueRead) || token.HasScope(ScopeQueueWrite) {
		t.Fatalf("scope check = %+v", token.Scopes)
	}
	if token.Expired(now) {
		t.Fatal("token without expires_at reported as expired")
	}
	token.ExpiresAt = &past
	if !token.Expired(now) {
		t.Fatal("past expiry not reported as expired")
	}
	token.ExpiresAt = &future
	if token.Expired(now) {
		t.Fatal("future expiry reported as expired")
	}
	admin := APITokenConfig{Name: "root", Scopes: []string{ScopeAdmin}}
	for _, scope := range append(append([]string{}, apiScopes...), "unknown:scope") {
		if !admin.HasScope(scope) {
			t.Fatalf("admin token does not grant %q", scope)
		}
	}
}

func TestTokenSecretEnvNamesAreReserved(t *testing.T) {
	cfg := Default()
	cfg.Server.TokenEnv = ""
	cfg.Server.Tokens = []APITokenConfig{
		{Name: "ci", Scopes: []string{ScopeQueueRead}, SecretEnv: "MAYFLY_CI_TOKEN"},
		{Name: "ops", Scopes: []string{ScopeAdmin}, SecretEnv: "MAYFLY_OPS_TOKEN"},
	}
	names := strings.Join(cfg.SecretEnvNames(), ",")
	if !strings.Contains(names, "MAYFLY_CI_TOKEN") || !strings.Contains(names, "MAYFLY_OPS_TOKEN") {
		t.Fatalf("SecretEnvNames = %s", names)
	}
}
