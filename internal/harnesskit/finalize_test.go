package harnesskit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/hayfever/mayfly/internal/platformclient"
	"github.com/hayfever/mayfly/internal/sessioncfg"
)

var errTestRun = errors.New("claude exited")

// TestFinalizeReportsCloseReason covers the reason the /finalize request
// carries. The control plane records the close reason there; reporting the
// terminal status in its place loses the reason the session ended, and a
// control close and a normal completion become indistinguishable.
func TestFinalizeReportsCloseReason(t *testing.T) {
	cases := []struct {
		name     string
		reason   string
		runErr   error
		wantStat string
		wantErr  string
	}{
		{name: "close reason", reason: "closed by operator", wantStat: "completed"},
		{name: "ttl reason", reason: "ttl expired", wantStat: "completed"},
		{name: "failed run keeps reason", reason: "budget exhausted", runErr: errTestRun, wantStat: "failed", wantErr: "claude exited"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got struct{ Status, Reason, Error string }
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/internal/v1/sessions/s1/artifacts":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"key":    "bundle.tar.gz",
						"uri":    "s3://bundle.tar.gz",
						"size":   1,
						"sha256": "abc",
					})
				case "/internal/v1/sessions/s1/finalize":
					var body struct {
						Status string `json:"status"`
						Reason string `json:"reason"`
						Error  string `json:"error"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					mu.Lock()
					got.Status, got.Reason, got.Error = body.Status, body.Reason, body.Error
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer server.Close()

			root := t.TempDir()
			cfg := sessioncfg.Config{
				SessionID:    "s1",
				Title:        "t",
				WorkspaceDir: filepath.Join(root, "workspace"),
				ArtifactsDir: filepath.Join(root, "artifacts"),
			}
			if err := Prepare(cfg); err != nil {
				t.Fatal(err)
			}

			client := platformclient.New(server.URL, "s1", "token")
			err := Finalize(context.Background(), client, cfg, tc.reason, tc.runErr)
			if tc.runErr == nil && err != nil {
				t.Fatalf("Finalize = %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if got.Status != tc.wantStat {
				t.Fatalf("status = %q, want %q", got.Status, tc.wantStat)
			}
			if got.Reason != tc.reason {
				t.Fatalf("reason = %q, want %q", got.Reason, tc.reason)
			}
			if got.Error != tc.wantErr {
				t.Fatalf("error = %q, want %q", got.Error, tc.wantErr)
			}
		})
	}
}
