package config

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// FuzzTokenSecretValidation checks the length rule and the error text for
// arbitrary bytes. A rejected secret must never appear in the error.
func FuzzTokenSecretValidation(f *testing.F) {
	f.Add("ci", "queue:read", "")
	f.Add("ci", "queue:read", strings.Repeat("a", MinTokenSecretLength-1))
	f.Add("ci", "queue:read", strings.Repeat("a", MinTokenSecretLength))
	f.Add("", "not-a-scope", strings.Repeat("z", 4096))

	f.Fuzz(func(t *testing.T, name, scope, secret string) {
		cfg := Default()
		cfg.Server.Tokens = []APITokenConfig{{
			Name:      name,
			Scopes:    []string{scope},
			SecretEnv: "MAYFLY_FUZZ_TOKEN",
			Secret:    secret,
		}}
		_ = cfg.Server.validateTokens()

		err := validateTokenSecret("server.tokens[0]", secret)
		if secret == "" {
			if err != nil {
				t.Fatalf("empty secret: %v", err)
			}
			return
		}
		if len(secret) < MinTokenSecretLength {
			if err == nil {
				t.Fatalf("secret of %d characters was accepted", len(secret))
			}
			const want = "server.tokens[0]: token secret must be at least 32 characters"
			if err.Error() != want {
				t.Fatalf("error = %q, want the fixed message %q", err, want)
			}
			return
		}
		if err != nil {
			t.Fatalf("secret of %d characters was rejected: %v", len(secret), err)
		}
	})
}

// FuzzTokenEnvSource drives token resolution and the token_env deprecation
// warning. For arbitrary inputs it asserts that a named token list always
// replaces token_env, that a short secret is rejected with the fixed error
// text, and that the warning appears exactly when token_env supplied a
// non-empty token, names both keys, and never carries the secret.
func FuzzTokenEnvSource(f *testing.F) {
	const (
		defaultEnv = "MAYFLY_API_TOKEN"
		customEnv  = "MAYFLY_FUZZ_ADMIN_TOKEN"
		namedEnv   = "MAYFLY_FUZZ_TOKEN"
	)
	f.Add(false, false, "", "", false)
	f.Add(false, false, strings.Repeat("a", MinTokenSecretLength), "", true)
	f.Add(false, true, strings.Repeat("b", MinTokenSecretLength), "", true)
	f.Add(false, true, strings.Repeat("c", MinTokenSecretLength-1), "", true)
	f.Add(false, false, "", "", true)
	f.Add(true, false, "", strings.Repeat("d", MinTokenSecretLength), true)
	f.Add(true, true, strings.Repeat("e", MinTokenSecretLength), strings.Repeat("f", MinTokenSecretLength), true)
	f.Add(true, false, "", "", false)
	f.Add(true, false, "", strings.Repeat("g", MinTokenSecretLength-1), true)

	f.Fuzz(func(t *testing.T, tokensPresent, customEnvName bool, tokenEnvSecret, tokensSecret string, tokenEnvSet bool) {
		// os.Setenv rejects a NUL byte, so such a value never reaches the
		// configuration. Skip it instead of asserting on an unset variable.
		if strings.IndexByte(tokenEnvSecret, 0) >= 0 || strings.IndexByte(tokensSecret, 0) >= 0 {
			t.Skip("an environment variable cannot hold a NUL byte")
		}
		envName := defaultEnv
		if customEnvName {
			envName = customEnv
		}
		// Save and restore every variable this execution writes, so one input
		// does not leak environment into the next.
		type savedEnv struct {
			name    string
			value   string
			present bool
		}
		saved := make([]savedEnv, 0, 3)
		for _, name := range []string{defaultEnv, customEnv, namedEnv} {
			value, present := os.LookupEnv(name)
			saved = append(saved, savedEnv{name: name, value: value, present: present})
		}
		defer func() {
			for _, s := range saved {
				if s.present {
					os.Setenv(s.name, s.value)
				} else {
					os.Unsetenv(s.name)
				}
			}
		}()
		os.Unsetenv(defaultEnv)
		os.Unsetenv(customEnv)
		os.Unsetenv(namedEnv)
		if tokenEnvSet {
			os.Setenv(envName, tokenEnvSecret)
		}
		if tokensPresent {
			os.Setenv(namedEnv, tokensSecret)
		}

		cfg := Default()
		if customEnvName {
			cfg.Server.TokenEnv = envName
		}
		if tokensPresent {
			cfg.Server.Tokens = []APITokenConfig{{
				Name:      "fuzz",
				Scopes:    []string{ScopeAdmin},
				SecretEnv: namedEnv,
			}}
		}

		h, restore := captureSlogHandler()
		defer restore()

		err := cfg.resolveSecrets()
		// Load logs the warning only after the rest of the load succeeded.
		if err == nil {
			cfg.warnDeprecatedTokenEnv()
		}
		text := h.text.String()

		wantErr := false
		var wantError string
		switch {
		case tokensPresent && tokensSecret == "":
			wantErr = true
			wantError = "server.tokens[0] (fuzz): environment variable " + namedEnv + " is not set"
		case tokensPresent && len(tokensSecret) < MinTokenSecretLength:
			wantErr = true
			wantError = "server.tokens[0] (fuzz) secret_env " + namedEnv +
				": token secret must be at least " + strconv.Itoa(MinTokenSecretLength) + " characters"
		case !tokensPresent && tokenEnvSet && tokenEnvSecret != "" && len(tokenEnvSecret) < MinTokenSecretLength:
			wantErr = true
			wantError = "server.token_env (" + envName + "): token secret must be at least " +
				strconv.Itoa(MinTokenSecretLength) + " characters"
		}
		if wantErr {
			if err == nil {
				t.Fatalf("accepted a rejected token: tokensPresent=%v tokenEnvSet=%v tokenEnvLen=%d tokensLen=%d",
					tokensPresent, tokenEnvSet, len(tokenEnvSecret), len(tokensSecret))
			}
			// The fixed message proves the error text does not carry the
			// secret, whatever bytes the fuzzer chose.
			if err.Error() != wantError {
				t.Fatalf("error = %q, want the fixed message %q", err, wantError)
			}
			if h.count != 0 {
				t.Fatalf("logged %d records for a rejected token: %s", h.count, text)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		warned := h.count == 1
		if h.count > 1 {
			t.Fatalf("logged %d records, want at most one: %s", h.count, text)
		}
		if tokensPresent {
			if cfg.AdminToken != "" {
				t.Fatalf("AdminToken was resolved from token_env while server.tokens is set")
			}
			tokens := cfg.APITokens()
			if len(tokens) != 1 || tokens[0].Name != "fuzz" || tokens[0].Secret != tokensSecret {
				t.Fatalf("tokens = %+v, want the named list", tokens)
			}
			if warned {
				t.Fatalf("logged a token_env warning while server.tokens replaced it: %s", text)
			}
			return
		}

		want := ""
		if tokenEnvSet {
			want = tokenEnvSecret
		}
		if cfg.AdminToken != want {
			t.Fatalf("AdminToken = %q, want %q", cfg.AdminToken, want)
		}
		tokens := cfg.APITokens()
		if want == "" {
			if tokens != nil {
				t.Fatalf("tokens = %+v, want nil", tokens)
			}
			if warned {
				t.Fatalf("logged a token_env warning without a token: %s", text)
			}
			return
		}
		if len(tokens) != 1 || tokens[0].Name != DefaultTokenName ||
			tokens[0].Secret != want || !tokens[0].HasScope(ScopeAdmin) {
			t.Fatalf("tokens = %+v, want one admin token named %q", tokens, DefaultTokenName)
		}
		if !warned {
			t.Fatalf("no token_env warning when token_env supplied the token")
		}
		if !strings.Contains(text, "server.token_env") || !strings.Contains(text, "server.tokens") {
			t.Fatalf("warning does not name both keys: %s", text)
		}
		if strings.Contains(text, want) {
			t.Fatalf("warning contains the token secret")
		}
	})
}
