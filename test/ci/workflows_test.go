// Package ci checks the end-to-end workflow policy that issue #112 asks for:
// every e2e job and every e2e step has a timeout, and the diagnostics collect
// and upload run when a step times out or a run is cancelled. It parses the
// repository's workflows, so a change that removes a timeout fails
// `go test ./test/ci/...`.
//
// The check is a property check over every workflow: every job and every step
// is examined, and a table of in-memory mutations proves that each property
// rejects a broken copy. See docs/formal-verification.md.
package ci

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	// e2eStepMinutes is about three times a typical 11-minute run, and it
	// stays above the 30-minute `go test -timeout` budget in hack/e2e.sh.
	e2eStepMinutes = 35
	// upgradeStepMinutes covers the install and the single upgrade test.
	upgradeStepMinutes = 15
)

// makeTargetRE matches a make invocation and its first target. A run script
// may call make after a separator or at the start of a line.
var makeTargetRE = regexp.MustCompile(`(?:^|[\s;&|(])make\s+([A-Za-z0-9_.-]+)`)

type step struct {
	Name           string         `yaml:"name"`
	Uses           string         `yaml:"uses"`
	Run            string         `yaml:"run"`
	If             string         `yaml:"if"`
	TimeoutMinutes any            `yaml:"timeout-minutes"`
	With           map[string]any `yaml:"with"`
}

func (s *step) withString(key string) string {
	got, _ := s.With[key].(string)
	return got
}

// uploadsArtifact reports whether the step uploads an artifact.
func (s *step) uploadsArtifact() bool {
	return strings.Contains(s.Uses, "actions/upload-artifact")
}

func (s *step) artifactName() string {
	return s.withString("name")
}

type job struct {
	Name           string  `yaml:"name"`
	TimeoutMinutes any     `yaml:"timeout-minutes"`
	Steps          []*step `yaml:"steps"`
}

func (j *job) step(pred func(*step) bool) int {
	for i, s := range j.Steps {
		if s != nil && pred(s) {
			return i
		}
	}
	return -1
}

type workflow struct {
	Jobs map[string]*job `yaml:"jobs"`
}

type repo struct {
	workflows map[string]*workflow
}

// jobRule names a job that must keep its e2e timeouts even if its run
// commands change, and the make targets that job must still contain.
type jobRule struct {
	workflow string
	job      string
	targets  []string
}

var jobRules = []jobRule{
	{workflow: "e2e.yml", job: "k3d", targets: []string{"e2e"}},
	{workflow: "e2e.yml", job: "upgrade", targets: []string{"e2e-up", "e2e-test"}},
	{workflow: "e2e-stability.yml", job: "e2e", targets: []string{"e2e"}},
}

func loadRepo(t *testing.T) *repo {
	t.Helper()
	root := filepath.Join("..", "..")
	if override := os.Getenv("CI_POLICY_ROOT"); override != "" {
		root = override
	}
	entries, err := os.ReadDir(filepath.Join(root, ".github", "workflows"))
	if err != nil {
		t.Fatalf("read workflows: %v", err)
	}
	r := &repo{workflows: map[string]*workflow{}}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || (!strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml")) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var w workflow
		if err := yaml.Unmarshal(raw, &w); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		r.workflows[name] = &w
	}
	if len(r.workflows) == 0 {
		t.Fatal("no workflows found")
	}
	return r
}

// minutes returns a literal timeout. A missing or expression-valued timeout
// is not a policy timeout: it cannot be compared, so it fails the check.
func minutes(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case uint64:
		return int(n), true
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	case string:
		got, err := strconv.Atoi(strings.TrimSpace(n))
		if err == nil {
			return got, true
		}
	}
	return 0, false
}

// e2eTarget maps a make target to the minimum step timeout it needs.
func e2eTarget(target string) (int, bool) {
	switch target {
	case "e2e":
		return e2eStepMinutes, true
	case "e2e-up", "e2e-test":
		return upgradeStepMinutes, true
	}
	return 0, false
}

// stepTargets returns the e2e make targets a step runs, with their minimum
// timeouts. A target such as e2e-down is not an e2e run and is ignored.
func stepTargets(s *step) map[string]int {
	targets := map[string]int{}
	if s == nil || s.Run == "" {
		return targets
	}
	for _, match := range makeTargetRE.FindAllStringSubmatch(s.Run, -1) {
		if minimum, ok := e2eTarget(match[1]); ok {
			targets[match[1]] = minimum
		}
	}
	return targets
}

// cancelSafe reports whether a condition is true when a step times out or a
// run is cancelled. always() is the preferred form.
func cancelSafe(cond string) bool {
	c := strings.TrimSpace(cond)
	c = strings.TrimPrefix(c, "${{")
	c = strings.TrimSuffix(c, "}}")
	c = strings.Join(strings.Fields(c), " ")
	if c == "always()" {
		return true
	}
	return strings.Contains(c, "||") &&
		strings.Contains(c, "failure()") &&
		strings.Contains(c, "cancelled()")
}

// isDiagnosticsUpload reports whether an artifact upload carries e2e
// diagnostics.
func isDiagnosticsUpload(s *step) bool {
	if !s.uploadsArtifact() {
		return false
	}
	return s.Name == "upload diagnostics" || strings.Contains(s.artifactName(), "e2e")
}

// check returns every policy violation, one line each. An empty result means
// the repository conforms.
func check(r *repo) []string {
	var v []string
	rules := map[string]map[string][]string{}
	for _, rule := range jobRules {
		if rules[rule.workflow] == nil {
			rules[rule.workflow] = map[string][]string{}
		}
		rules[rule.workflow][rule.job] = rule.targets
	}

	names := make([]string, 0, len(r.workflows))
	for name := range r.workflows {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		w := r.workflows[name]
		jobIDs := make([]string, 0, len(w.Jobs))
		for id := range w.Jobs {
			jobIDs = append(jobIDs, id)
		}
		sort.Strings(jobIDs)
		for _, id := range jobIDs {
			j := w.Jobs[id]
			if j == nil {
				continue
			}
			v = append(v, checkJob(name, id, j, rules[name][id])...)
		}
	}
	for _, rule := range jobRules {
		w, ok := r.workflows[rule.workflow]
		if !ok {
			v = append(v, fmt.Sprintf("%s: missing", rule.workflow))
			continue
		}
		if _, ok := w.Jobs[rule.job]; !ok {
			v = append(v, fmt.Sprintf("%s: job %s is missing", rule.workflow, rule.job))
		}
	}
	return v
}

func checkJob(name, id string, j *job, required []string) []string {
	// Identify the job: a named e2e job, or any job that runs an e2e target.
	targets := map[string]int{}
	for _, s := range j.Steps {
		for target, minimum := range stepTargets(s) {
			targets[target] = minimum
		}
	}
	if len(targets) == 0 && required == nil {
		return nil
	}

	where := fmt.Sprintf("%s: job %s", name, id)
	var v []string

	for _, target := range required {
		if _, ok := targets[target]; !ok {
			v = append(v, fmt.Sprintf("%s: must run make %s", where, target))
		}
	}

	jobTimeout, jobOK := minutes(j.TimeoutMinutes)
	if !jobOK {
		v = append(v, fmt.Sprintf("%s: must set timeout-minutes", where))
	}

	maxStep := 0
	for _, s := range j.Steps {
		if s == nil {
			continue
		}
		stepMin := 0
		for _, want := range stepTargets(s) {
			if want > stepMin {
				stepMin = want
			}
		}
		if stepMin == 0 {
			continue
		}
		stepWhere := fmt.Sprintf("%s step %q", where, s.Name)
		got, ok := minutes(s.TimeoutMinutes)
		if !ok {
			v = append(v, fmt.Sprintf("%s: must set timeout-minutes of at least %d", stepWhere, stepMin))
			continue
		}
		if got < stepMin {
			v = append(v, fmt.Sprintf("%s: timeout-minutes must be at least %d, got %d", stepWhere, stepMin, got))
		}
		if got > maxStep {
			maxStep = got
		}
	}
	if jobOK && maxStep > 0 && jobTimeout <= maxStep {
		v = append(v, fmt.Sprintf("%s: the job timeout (%d) must be greater than the step timeout (%d), so the always() diagnostics can run", where, jobTimeout, maxStep))
	}

	v = append(v, checkDiagnostics(name, id, j)...)
	return v
}

func checkDiagnostics(name, id string, j *job) []string {
	where := fmt.Sprintf("%s: job %s", name, id)
	var v []string

	upload := -1
	for i, s := range j.Steps {
		if s == nil || !isDiagnosticsUpload(s) {
			continue
		}
		stepWhere := fmt.Sprintf("%s step %q", where, s.Name)
		if !cancelSafe(s.If) {
			v = append(v, fmt.Sprintf("%s: the diagnostics upload must run on cancel (if: always()), got %q", stepWhere, s.If))
		}
		if s.Name == "upload diagnostics" && upload < 0 {
			upload = i
		}
	}
	if upload < 0 {
		return append(v, fmt.Sprintf("%s: no upload diagnostics step", where))
	}

	// A collect step must run before the upload, tolerate a killed suite, and
	// read the cluster: the suite's own artifacts do not exist after a step
	// timeout, so kubectl is the only remaining source.
	for _, s := range j.Steps[:upload] {
		if s == nil || s.Run == "" || s.uploadsArtifact() {
			continue
		}
		if cancelSafe(s.If) && strings.Contains(s.Run, "kubectl") {
			return v
		}
	}
	return append(v, fmt.Sprintf("%s: must collect diagnostics with if: always() before the upload", where))
}

func TestWorkflowE2EPolicy(t *testing.T) {
	for _, violation := range check(loadRepo(t)) {
		t.Error(violation)
	}
}

// TestWorkflowE2EPolicyRejectsBrokenCopies is the negative check: each
// mutation is a plausible way to lose the timeout or the diagnostics, and the
// check must report it.
func TestWorkflowE2EPolicyRejectsBrokenCopies(t *testing.T) {
	mutations := []struct {
		name   string
		want   string
		mutate func(*repo)
	}{
		{
			name: "the e2e step loses its timeout",
			want: `e2e.yml: job k3d step "e2e": must set timeout-minutes`,
			mutate: func(r *repo) {
				j := r.workflows["e2e.yml"].Jobs["k3d"]
				i := j.step(func(s *step) bool { return s.Name == "e2e" })
				j.Steps[i].TimeoutMinutes = nil
			},
		},
		{
			name: "the e2e step timeout drops below the suite budget",
			want: "timeout-minutes must be at least 35",
			mutate: func(r *repo) {
				j := r.workflows["e2e.yml"].Jobs["k3d"]
				i := j.step(func(s *step) bool { return s.Name == "e2e" })
				j.Steps[i].TimeoutMinutes = 20
			},
		},
		{
			name: "the e2e job loses its timeout",
			want: "e2e.yml: job k3d: must set timeout-minutes",
			mutate: func(r *repo) {
				r.workflows["e2e.yml"].Jobs["k3d"].TimeoutMinutes = nil
			},
		},
		{
			name: "the job timeout no longer leaves room for diagnostics",
			want: "must be greater than the step timeout",
			mutate: func(r *repo) {
				r.workflows["e2e.yml"].Jobs["k3d"].TimeoutMinutes = e2eStepMinutes
			},
		},
		{
			name: "the upgrade step timeout is dropped",
			want: `e2e.yml: job upgrade step "upgrade test": must set timeout-minutes`,
			mutate: func(r *repo) {
				j := r.workflows["e2e.yml"].Jobs["upgrade"]
				i := j.step(func(s *step) bool { return s.Name == "upgrade test" })
				j.Steps[i].TimeoutMinutes = nil
			},
		},
		{
			name: "the diagnostics upload runs only on failure",
			want: "must run on cancel",
			mutate: func(r *repo) {
				j := r.workflows["e2e.yml"].Jobs["k3d"]
				i := j.step(func(s *step) bool { return s.Name == "upload diagnostics" })
				j.Steps[i].If = "failure()"
			},
		},
		{
			name: "the always() diagnostics collect is removed",
			want: "must collect diagnostics with if: always() before the upload",
			mutate: func(r *repo) {
				j := r.workflows["e2e-stability.yml"].Jobs["e2e"]
				steps := j.Steps[:0]
				for _, s := range j.Steps {
					if s != nil && s.Name == "collect diagnostics" {
						continue
					}
					steps = append(steps, s)
				}
				j.Steps = steps
			},
		},
		{
			name: "the diagnostics upload is removed",
			want: "no upload diagnostics step",
			mutate: func(r *repo) {
				j := r.workflows["e2e.yml"].Jobs["upgrade"]
				steps := j.Steps[:0]
				for _, s := range j.Steps {
					if s != nil && s.Name == "upload diagnostics" {
						continue
					}
					steps = append(steps, s)
				}
				j.Steps = steps
			},
		},
		{
			name: "an e2e job is added to ci.yml without timeouts",
			want: "ci.yml: job e2e: must set timeout-minutes",
			mutate: func(r *repo) {
				r.workflows["ci.yml"].Jobs["e2e"] = &job{
					Steps: []*step{{Name: "e2e", Run: "make e2e"}},
				}
			},
		},
	}
	for _, tt := range mutations {
		t.Run(tt.name, func(t *testing.T) {
			r := loadRepo(t)
			tt.mutate(r)
			violations := check(r)
			if len(violations) == 0 {
				t.Fatalf("the check accepted a broken copy")
			}
			if !strings.Contains(strings.Join(violations, "\n"), tt.want) {
				t.Fatalf("violations do not mention %q:\n%s", tt.want, strings.Join(violations, "\n"))
			}
		})
	}
}
