package triggers

import (
	"bytes"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hayfever/mayfly/internal/config"
)

// FuzzGenericDatadogTimestampHMAC checks the timestamp_window verification for
// generic and datadog triggers. With the window on, an HMAC over
// "<ts>.<body>" is accepted inside the window; a missing, non-integer, or
// out-of-window timestamp is unauthorized; and a captured signature fails with
// a substituted timestamp or body. With the window off, a body-only HMAC and
// the static token are accepted exactly as before.
func FuzzGenericDatadogTimestampHMAC(f *testing.F) {
	f.Add("gen-secret", []byte(`{"prompt":"triage this"}`), int64(0), uint8(0), uint8(1))
	f.Add("dd-secret", []byte(`{"title":"High error rate","text":"5xx above threshold"}`), int64(0), uint8(1), uint8(1))
	f.Add("gen-secret", []byte(`{"prompt":"stale"}`), int64(-600), uint8(0), uint8(1))
	f.Add("dd-secret", []byte(`{"text":"ahead"}`), int64(600), uint8(1), uint8(1))
	f.Add("gen-secret", []byte(`{"prompt":"off"}`), int64(0), uint8(0), uint8(0))
	f.Fuzz(func(t *testing.T, secret string, body []byte, delta int64, kind, mode uint8) {
		// Keep the offset inside a range that still exercises both sides of
		// the window without overflowing the timestamp.
		if delta > 3600 {
			delta = 3600
		}
		if delta < -3600 {
			delta = -3600
		}
		typ := "generic"
		if kind&1 != 0 {
			typ = "datadog"
		}
		cfg := config.TriggerConfig{Name: typ, Type: typ, Secret: secret}
		if mode&1 != 0 {
			cfg.TimestampWindow = config.Duration(5 * time.Minute)
		}

		// The timestamp is computed here, not stored in the corpus, so the
		// window check stays meaningful at run time.
		ts := strconv.FormatInt(time.Now().Unix()+delta, 10)
		tsig := timestampedHMAC(secret, ts, body)
		bodySig := hmacHex(secret, body)
		signatureHeader := "X-Mayfly-Signature-256"
		if kind&2 != 0 {
			signatureHeader = "X-Hub-Signature-256"
			tsig = "sha256=" + tsig
			bodySig = "sha256=" + bodySig
		}

		if cfg.TimestampWindow.Std() == 0 {
			// Timestamp enforcement off: the body-only HMAC and the static
			// token keep working, and the timestamp header is ignored.
			for name, h := range map[string]http.Header{
				"body-only signature": fuzzHeader(signatureHeader, bodySig),
				"static token":        fuzzHeader("X-Mayfly-Token", secret),
				"timestamp ignored": fuzzHeader(
					signatureHeader, bodySig,
					timestampHeader, ts,
				),
			} {
				if secret == "" {
					continue
				}
				if _, err := Parse(cfg, h, body); errors.Is(err, ErrUnauthorized) {
					t.Fatalf("%s: legacy %s rejected with the window off: %v", typ, name, err)
				}
			}
			return
		}

		h := fuzzHeader(
			timestampHeader, ts,
			signatureHeader, tsig,
		)
		if secret == "" {
			if _, err := Parse(cfg, h, body); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("empty secret with the window on returned %v, want ErrUnauthorized", err)
			}
			return
		}

		_, err := Parse(cfg, h, body)
		switch d := fuzzAbs(delta); {
		case d <= 240:
			if errors.Is(err, ErrUnauthorized) {
				t.Fatalf("%s: in-window timestamp rejected (delta %d): %v", typ, delta, err)
			}
			fuzzCheckError(t, err)
		case d >= 360:
			if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("%s: out-of-window timestamp accepted (delta %d): %v", typ, delta, err)
			}
		default:
			fuzzCheckError(t, err)
		}

		// Missing, malformed, and body-only credentials fail. A body-only HMAC
		// is replayable, so the window refuses it even inside the window.
		for name, bad := range map[string]http.Header{
			"missing timestamp": fuzzHeader(signatureHeader, tsig),
			"non-integer timestamp": fuzzHeader(
				timestampHeader, "not-a-number",
				signatureHeader, tsig),
			"body-only signature": fuzzHeader(
				timestampHeader, ts,
				signatureHeader, bodySig),
			"static token": fuzzHeader(
				timestampHeader, ts,
				"X-Mayfly-Token", secret),
			"flipped signature": fuzzHeader(
				timestampHeader, ts,
				signatureHeader, fuzzFlipHex(strings.TrimPrefix(tsig, "sha256="))),
			"truncated signature": fuzzHeader(
				timestampHeader, ts,
				signatureHeader, tsig[:len(tsig)-1]),
		} {
			if _, err := Parse(cfg, bad, body); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("%s: %s returned %v, want ErrUnauthorized", typ, name, err)
			}
		}

		// A captured body replayed under a fresh timestamp header fails
		// because the signature covers the timestamp it was issued with.
		// Pick a timestamp inside the window that differs from the signed one.
		replaySeconds := time.Now().Unix() + 30
		replayTS := strconv.FormatInt(replaySeconds, 10)
		if replayTS == ts {
			replayTS = strconv.FormatInt(replaySeconds+1, 10)
		}
		replay := fuzzHeader(
			timestampHeader, replayTS,
			signatureHeader, tsig,
		)
		if _, err := Parse(cfg, replay, body); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%s: replayed body with a substituted timestamp returned %v, want ErrUnauthorized", typ, err)
		}

		if mutated := fuzzFlip(body); !bytes.Equal(mutated, body) {
			if _, err := Parse(cfg, h, mutated); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("%s: mutated body returned %v, want ErrUnauthorized", typ, err)
			}
		}
		wrongSecret := config.TriggerConfig{
			Name:            typ,
			Type:            typ,
			Secret:          secret + "x",
			TimestampWindow: cfg.TimestampWindow,
		}
		if _, err := Parse(wrongSecret, h, body); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%s: signature for another secret returned %v, want ErrUnauthorized", typ, err)
		}
	})
}
