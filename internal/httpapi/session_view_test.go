package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hayfever/mayfly/internal/model"
)

// TestPublicSessionHidesInternals checks the projection that keeps runtime
// backend, pod name, artifact store URI, and the in-flight reservation out of
// the API. Usage and the resolved budget are public.
func TestPublicSessionHidesInternals(t *testing.T) {
	view := newAPISession(model.Session{
		ID:      "s1",
		Backend: "kubernetes",
		PodName: "mayfly-s1",
		Artifact: &model.ArtifactInfo{
			Key:    "sessions/s1/bundle.tar.gz",
			URI:    "file:///var/lib/mayfly/artifacts/s1",
			Size:   10,
			SHA256: strings.Repeat("a", 64),
		},
		LLMUsage:         &model.LLMUsage{PromptTokens: 5, CompletionTokens: 6, Requests: 1, EstimatedCalls: 1},
		LLMBudget:        &model.LLMBudget{MaxTokens: 100, MaxRequests: 2},
		LLMPendingTokens: 42,
	})
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{`"backend"`, `"pod_name"`, `"uri"`, `"llm_pending_tokens"`} {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("session view exposes %s: %s", banned, raw)
		}
	}
	for _, want := range []string{`"artifact"`, `"llm_usage"`, `"llm_budget"`, `"prompt_tokens"`, `"max_tokens"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("session view is missing %s: %s", want, raw)
		}
	}

	server, mgr := sessionServer(t, 1)
	handler := server.Handler()
	id := mgr.List()[0].ID
	for _, rec := range []*httptest.ResponseRecorder{
		adminRequest(t, handler, http.MethodGet, "/api/v1/sessions", ""),
		adminRequest(t, handler, http.MethodGet, "/api/v1/sessions/"+id, ""),
		adminRequest(t, handler, http.MethodPost, "/api/v1/sessions", `{"prompt":"new one","agent":"helper"}`),
	} {
		if rec.Code >= 300 {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		for _, banned := range []string{`"backend"`, `"pod_name"`, `"uri"`, `"llm_pending_tokens"`} {
			if strings.Contains(rec.Body.String(), banned) {
				t.Fatalf("response exposes %s: %s", banned, rec.Body.String())
			}
		}
	}
}

// TestCreateSessionOneShot checks the request flag reaches the session record
// and the public view, and that an omitted key leaves a normal session.
func TestCreateSessionOneShot(t *testing.T) {
	server, _ := sessionServer(t, 1)
	handler := server.Handler()

	for _, tc := range []struct {
		name  string
		body  string
		want  bool
		field bool
	}{
		{"explicit true", `{"prompt":"batch","agent":"helper","one_shot":true}`, true, true},
		{"explicit false", `{"prompt":"batch","agent":"helper","one_shot":false}`, false, false},
		{"omitted", `{"prompt":"batch","agent":"helper"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := adminRequest(t, handler, http.MethodPost, "/api/v1/sessions", tc.body)
			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			var out struct {
				Session map[string]any `json:"session"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			got, present := out.Session["one_shot"]
			if present != tc.field {
				t.Fatalf("one_shot present = %v, want %v: %s", present, tc.field, rec.Body.String())
			}
			if present && got != tc.want {
				t.Fatalf("one_shot = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestOpenAPIDocumentsOneShot keeps the spec honest: the create request and
// the session object both name the flag, and neither requires it.
func TestOpenAPIDocumentsOneShot(t *testing.T) {
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string                  `yaml:"required"`
				Properties map[string]map[string]any `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	loadSpec(t, &doc)
	for _, schema := range []string{"CreateSessionRequest", "Session"} {
		entry, ok := doc.Components.Schemas[schema]
		if !ok {
			t.Fatalf("spec has no %s schema", schema)
		}
		prop, ok := entry.Properties["one_shot"]
		if !ok {
			t.Fatalf("%s schema does not expose one_shot", schema)
		}
		if prop["type"] != "boolean" {
			t.Fatalf("%s one_shot type = %v", schema, prop["type"])
		}
		for _, required := range entry.Required {
			if required == "one_shot" {
				t.Fatalf("%s requires one_shot", schema)
			}
		}
	}
}
