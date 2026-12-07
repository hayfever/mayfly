package project

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hayfever/mayfly/internal/skills"
)

// playbooks is the committed example set. A playbook is documentation only if
// it also loads, so this test runs every one through the real loader. A field
// the loader does not know, a schedule whose source is missing, or a skill the
// agent names but that is not on disk fails here instead of in a reader's
// first run.
// sourcesPromptData is the minimum template data a schedule prompt reads. The
// playbooks render a change list, so one changed document is enough to prove
// the template runs.
var sourcesPromptData = map[string]any{
	"Date":     "2026-01-02",
	"Schedule": "watch-pricing",
	"Source":   "watch-pages",
	"Changes": []map[string]any{{
		"Name":   "pricing",
		"Label":  "pricing",
		"URL":    "https://example.com/pricing",
		"Status": "changed",
		"Diff":   "- $10\n+ $12",
	}},
	"New":    []map[string]any{},
	"Errors": []map[string]any{},
	"Totals": map[string]int{"Pages": 1, "Changed": 1},
}

var playbooks = []struct {
	dir   string
	agent string
	// schedule is the schedule name the bundle declares, empty when it
	// declares none.
	schedule string
	source   string
}{
	{dir: "datadog-triage", agent: "incident"},
	{dir: "github-review", agent: "reviewer"},
	{dir: "memory-mcp", agent: "memory-assistant"},
	{dir: "scheduled-source", agent: "watcher", schedule: "watch-pricing", source: "watch-pages"},
}

// harnessExamples are the alternate-harness manifests. They name a harness
// executable the image must supply, so the loader must accept the manifest and
// keep the harness name; the executable itself is the image's job.
var harnessExamples = []struct {
	dir     string
	agent   string
	harness string
}{
	{dir: "claude-code", agent: "claude", harness: "claude"},
	{dir: "codex", agent: "codex", harness: "codex"},
	{dir: "pi-agent", agent: "pi", harness: "pi"},
}

// TestHarnessExamplesLoad loads every alternate-harness manifest and checks the
// harness name reaches the built agent.
func TestHarnessExamplesLoad(t *testing.T) {
	root := filepath.Join("..", "..", "examples")
	for _, ex := range harnessExamples {
		t.Run(ex.dir, func(t *testing.T) {
			bundle, err := Load([]string{filepath.Join(root, ex.dir)}, Options{Concurrency: 1, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("load %s: %v", ex.dir, err)
			}
			agent, ok := bundle.Agent(ex.agent)
			if !ok {
				t.Fatalf("%s has no agent %q", ex.dir, ex.agent)
			}
			if agent.Harness != ex.harness {
				t.Fatalf("%s harness = %q, want %q", ex.dir, agent.Harness, ex.harness)
			}
		})
	}
}

// TestPlaybooksLoad loads every example playbook and checks the pieces the
// README promises: the agent, its skill, and any schedule and source.
func TestPlaybooksLoad(t *testing.T) {
	t.Setenv("FIRECRAWL_API_KEY", "test-key")
	// The examples live in the repository, not in a test temp directory.
	root := filepath.Join("..", "..", "examples")
	skillDir := filepath.Join(root, "skills")
	loaded, err := skills.Load([]string{skillDir}, nil, skills.Options{})
	if err != nil {
		t.Fatalf("load example skills: %v", err)
	}
	skillNames := map[string]bool{}
	for _, s := range loaded {
		skillNames[s.Name] = true
	}

	for _, pb := range playbooks {
		t.Run(pb.dir, func(t *testing.T) {
			dir := filepath.Join(root, "playbooks", pb.dir)
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				t.Fatalf("playbook directory %s is missing", dir)
			}
			bundle, err := Load([]string{dir}, Options{Concurrency: 1, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("load %s: %v", pb.dir, err)
			}
			if len(bundle.Agents) != 1 {
				t.Fatalf("%s has %d agents, want 1", pb.dir, len(bundle.Agents))
			}
			agent := bundle.Agents[0]
			if agent.Name != pb.agent {
				t.Fatalf("%s agent = %q, want %q", pb.dir, agent.Name, pb.agent)
			}
			// Every skill the agent names must exist in the example set, or a
			// reader who copies the playbook gets a startup failure.
			if agent.Skills != nil {
				for _, skill := range *agent.Skills {
					if !skillNames[skill] {
						t.Errorf("%s names skill %q, which examples/skills does not define", pb.dir, skill)
					}
				}
			}
			if pb.schedule == "" {
				if len(bundle.Schedules) != 0 {
					t.Errorf("%s declares %d schedules, want none", pb.dir, len(bundle.Schedules))
				}
				return
			}
			schedule, ok := bundle.Schedule(pb.schedule)
			if !ok {
				t.Fatalf("%s has no schedule %q", pb.dir, pb.schedule)
			}
			if schedule.Source != pb.source {
				t.Fatalf("%s schedule source = %q, want %q", pb.dir, schedule.Source, pb.source)
			}
			if _, ok := bundle.Sources[pb.source]; !ok {
				t.Fatalf("%s has no source %q", pb.dir, pb.source)
			}
			if bundle.Plans[pb.schedule] == nil {
				t.Fatalf("%s has no compiled plan for %q", pb.dir, pb.schedule)
			}
			if rendered, err := schedule.Prompt.Render(sourcesPromptData); err != nil {
				t.Errorf("%s schedule prompt does not render: %v", pb.dir, err)
			} else if !strings.Contains(rendered, "changed") {
				t.Errorf("%s schedule prompt does not render the change list", pb.dir)
			}
		})
	}
}
