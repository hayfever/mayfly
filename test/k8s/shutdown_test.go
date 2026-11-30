// This file checks the control-plane shutdown contract in the plain kustomize
// manifests under deploy/k8s. It builds the base kustomization, the base plus
// the optional preStop component, and the local overlay with `kubectl
// kustomize`, then reads the Deployment and the ConfigMap that holds
// config.yaml.
//
// Kustomize has no equivalent of the chart's `fail`, so the invariant lives in
// checkShutdown. The negative cases feed a built manifest with one value
// broken to that checker and expect an error. The hook is a component, not
// part of the base, because the native Sleep action needs Kubernetes 1.30+.

package k8s

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// shutdownManifest is the part of one built object this check reads.
type shutdownManifest struct {
	Kind     string            `yaml:"kind"`
	Metadata objectMeta        `yaml:"metadata"`
	Data     map[string]string `yaml:"data"`
	Spec     shutdownSpec      `yaml:"spec"`
}

type objectMeta struct {
	Name      string `yaml:"name"`
	Namespace string `yaml:"namespace"`
}

type shutdownSpec struct {
	Template shutdownTemplate `yaml:"template"`
}

type shutdownTemplate struct {
	Spec shutdownPodSpec `yaml:"spec"`
}

type shutdownPodSpec struct {
	TerminationGracePeriodSeconds *int64              `yaml:"terminationGracePeriodSeconds"`
	Containers                    []shutdownContainer `yaml:"containers"`
}

type shutdownContainer struct {
	Name      string             `yaml:"name"`
	Lifecycle *shutdownLifecycle `yaml:"lifecycle"`
}

type shutdownLifecycle struct {
	PreStop *shutdownHandler `yaml:"preStop"`
}

// shutdownHandler holds the actions the manifests may render under preStop.
// The check asserts that only sleep is present: the distroless mayflyd image
// has no shell or sleep binary, so an exec hook would fail at termination
// time.
type shutdownHandler struct {
	Sleep   *shutdownSleep `yaml:"sleep"`
	Exec    map[string]any `yaml:"exec"`
	HTTPGet map[string]any `yaml:"httpGet"`
}

type shutdownSleep struct {
	Seconds int `yaml:"seconds"`
}

// shutdownRender is the pair of objects the shutdown check inspects.
type shutdownRender struct {
	deployment shutdownManifest
	config     shutdownManifest
}

// shutdownExpectation is the contract a build must satisfy.
type shutdownExpectation struct {
	Budget      string // server.shutdown_budget, for example "25s"
	HookSeconds int    // 0 means the mayflyd container has no lifecycle block
	Grace       int64  // terminationGracePeriodSeconds
}

// serverConfig is the part of the built config.yaml the check reads.
type serverConfig struct {
	Server map[string]any `yaml:"server"`
}

const (
	requireKustomizeEnv  = "MAYFLY_REQUIRE_KUSTOMIZE"
	kustomizeDirEnv      = "MAYFLY_KUSTOMIZE_DIR"
	defaultK8sDir        = "../../deploy/k8s"
	mayflydContainerName = "mayflyd"
	defaultBudget        = 25
	defaultPreStop       = 5
	defaultGrace         = 35
)

// kubectlPath returns kubectl from PATH. It skips the test unless
// MAYFLY_REQUIRE_KUSTOMIZE=1, which turns a missing binary into a failure.
func kubectlPath(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("kubectl")
	if err == nil {
		return path
	}
	if os.Getenv(requireKustomizeEnv) == "1" {
		t.Fatalf("kubectl is required when %s=1: %v", requireKustomizeEnv, err)
	}
	t.Skipf("kubectl not on PATH; set %s=1 to fail instead", requireKustomizeEnv)
	return ""
}

// resolveK8sDir returns the absolute path to deploy/k8s.
func resolveK8sDir(t *testing.T) string {
	t.Helper()
	dir := defaultK8sDir
	if override := os.Getenv(kustomizeDirEnv); override != "" {
		dir = override
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("resolve manifests directory %q: %v", dir, err)
	}
	if _, err := os.Stat(filepath.Join(abs, "base", "kustomization.yaml")); err != nil {
		t.Fatalf("manifests directory %q has no base/kustomization.yaml: %v", abs, err)
	}
	return abs
}

// buildKustomization runs `kubectl kustomize` and returns the Deployment and
// the ConfigMap that holds config.yaml. loadRestrictor allows the build to
// read outside its root, which the local overlay needs for examples/ and a
// temporary compose directory needs for the repository.
func buildKustomization(t *testing.T, kubectl, dir string, loadRestrictor bool) shutdownRender {
	t.Helper()
	args := []string{"kustomize"}
	if loadRestrictor {
		args = append(args, "--load-restrictor=LoadRestrictionsNone")
	}
	args = append(args, dir)

	cmd := exec.Command(kubectl, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("kubectl %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}

	var got shutdownRender
	decoder := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var built shutdownManifest
		err := decoder.Decode(&built)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode built manifest: %v", err)
		}
		switch built.Kind {
		case "Deployment":
			if built.Metadata.Name == "mayflyd" {
				got.deployment = built
			}
		case "ConfigMap":
			if _, ok := built.Data["config.yaml"]; ok {
				got.config = built
			}
		}
	}
	if got.deployment.Kind == "" {
		t.Fatalf("%s builds no mayflyd Deployment", dir)
	}
	if got.config.Kind == "" {
		t.Fatalf("%s builds no ConfigMap with config.yaml", dir)
	}
	return got
}

// composeOverlay writes a temporary kustomization that includes the named
// paths from the manifests directory, then returns the temporary directory.
// Paths are relative so kustomize reads the repository directly.
func composeOverlay(t *testing.T, k8sDir string, resources, components []string) string {
	t.Helper()
	dir := t.TempDir()
	var body strings.Builder
	body.WriteString("apiVersion: kustomize.config.k8s.io/v1beta1\n")
	body.WriteString("kind: Kustomization\n")
	writePaths := func(key string, paths []string) {
		if len(paths) == 0 {
			return
		}
		body.WriteString(key + ":\n")
		for _, path := range paths {
			rel, err := filepath.Rel(dir, filepath.Join(k8sDir, path))
			if err != nil {
				t.Fatalf("relative path for %q: %v", path, err)
			}
			fmt.Fprintf(&body, "  - %s\n", rel)
		}
	}
	writePaths("resources", resources)
	writePaths("components", components)

	path := filepath.Join(dir, "kustomization.yaml")
	if err := os.WriteFile(path, []byte(body.String()), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return dir
}

// mayflydContainer returns the control-plane container from a built pod spec.
func mayflydContainer(got shutdownRender) (shutdownContainer, bool) {
	for _, container := range got.deployment.Spec.Template.Spec.Containers {
		if container.Name == mayflydContainerName {
			return container, true
		}
	}
	return shutdownContainer{}, false
}

// checkShutdown asserts the preStop hook, the grace period, the rendered
// budget, and the invariant that the budget plus the hook is strictly smaller
// than the grace period. Every value comes from the manifest, so a broken
// manifest is rejected even when the caller expects the shipped defaults.
func checkShutdown(got shutdownRender, want shutdownExpectation) error {
	var issues []string

	grace := got.deployment.Spec.Template.Spec.TerminationGracePeriodSeconds
	if grace == nil {
		issues = append(issues, "Deployment has no terminationGracePeriodSeconds")
	} else if *grace != want.Grace {
		issues = append(issues, fmt.Sprintf("terminationGracePeriodSeconds = %d, want %d", *grace, want.Grace))
	}

	raw := got.config.Data["config.yaml"]
	var config serverConfig
	if err := yaml.Unmarshal([]byte(raw), &config); err != nil {
		issues = append(issues, fmt.Sprintf("decode config.yaml: %v", err))
	}
	budgetValue, hasBudget := config.Server["shutdown_budget"]
	budgetText := fmt.Sprint(budgetValue)
	if !hasBudget {
		issues = append(issues, "config.yaml has no server.shutdown_budget")
	} else if budgetText != want.Budget {
		issues = append(issues, fmt.Sprintf("server.shutdown_budget = %q, want %q", budgetText, want.Budget))
	}

	hookSeconds := 0
	container, found := mayflydContainer(got)
	switch {
	case !found:
		issues = append(issues, fmt.Sprintf("Deployment has no %q container", mayflydContainerName))
	case container.Lifecycle == nil:
		if want.HookSeconds > 0 {
			issues = append(issues, fmt.Sprintf("%q has no lifecycle.preStop hook; want sleep.seconds=%d", mayflydContainerName, want.HookSeconds))
		}
	case container.Lifecycle.PreStop == nil:
		if want.HookSeconds > 0 {
			issues = append(issues, fmt.Sprintf("%q has a lifecycle block without preStop; want sleep.seconds=%d", mayflydContainerName, want.HookSeconds))
		} else {
			issues = append(issues, fmt.Sprintf("%q renders a lifecycle block; want none", mayflydContainerName))
		}
	default:
		hook := container.Lifecycle.PreStop
		if hook.Exec != nil {
			issues = append(issues, "preStop has an exec action; the distroless image has no shell or sleep binary")
		}
		if hook.HTTPGet != nil {
			issues = append(issues, "preStop has an httpGet action; want the native sleep action only")
		}
		if hook.Sleep == nil {
			issues = append(issues, "preStop has no native sleep action")
		} else {
			hookSeconds = hook.Sleep.Seconds
			if hookSeconds != want.HookSeconds {
				issues = append(issues, fmt.Sprintf("preStop sleep.seconds = %d, want %d", hookSeconds, want.HookSeconds))
			}
		}
	}

	budgetWindow, err := time.ParseDuration(budgetText)
	if err != nil {
		issues = append(issues, fmt.Sprintf("parse server.shutdown_budget %q: %v", budgetText, err))
	} else if grace != nil {
		stopWindow := budgetWindow + time.Duration(hookSeconds)*time.Second
		if stopWindow >= time.Duration(*grace)*time.Second {
			issues = append(issues, fmt.Sprintf(
				"shutdown invariant broken: budget %s plus preStop %ds is not strictly less than grace %ds",
				budgetText, hookSeconds, *grace))
		}
	}

	if len(issues) > 0 {
		return errors.New(strings.Join(issues, "; "))
	}
	return nil
}

// TestBaseShutdownDefaults asserts that deploy/k8s/base sets the 35 second
// grace period and the 25s budget, and renders no preStop hook. The base
// stays free of the hook so it works on Kubernetes 1.27+.
func TestBaseShutdownDefaults(t *testing.T) {
	kubectl := kubectlPath(t)
	k8sDir := resolveK8sDir(t)
	got := buildKustomization(t, kubectl, filepath.Join(k8sDir, "base"), false)
	want := shutdownExpectation{Budget: "25s", HookSeconds: 0, Grace: defaultGrace}
	if err := checkShutdown(got, want); err != nil {
		t.Fatalf("deploy/k8s/base breaks the shutdown contract: %v", err)
	}
}

// TestPreStopComponent asserts that base plus the prestop component keeps the
// 35 second grace period and the 25s budget, and adds a 5 second native Sleep
// hook to mayflyd with no exec or httpGet action.
func TestPreStopComponent(t *testing.T) {
	kubectl := kubectlPath(t)
	k8sDir := resolveK8sDir(t)
	dir := composeOverlay(t, k8sDir, []string{"base"}, []string{"components/prestop"})
	got := buildKustomization(t, kubectl, dir, true)
	want := shutdownExpectation{Budget: "25s", HookSeconds: defaultPreStop, Grace: defaultGrace}
	if err := checkShutdown(got, want); err != nil {
		t.Fatalf("base plus components/prestop breaks the shutdown contract: %v", err)
	}
	if defaultBudget+defaultPreStop >= defaultGrace {
		t.Fatalf("defaults break the invariant: %d + %d >= %d", defaultBudget, defaultPreStop, defaultGrace)
	}
}

// TestLocalOverlayShutdown asserts that deploy/k8s/overlays/local keeps the
// 35 second grace period and the 25s budget from base, and does not include
// the prestop component. The overlay is what hack/k3d-up.sh applies, so the
// hook must stay opt-in and out of e2e pod-deletion timing.
func TestLocalOverlayShutdown(t *testing.T) {
	kubectl := kubectlPath(t)
	k8sDir := resolveK8sDir(t)
	got := buildKustomization(t, kubectl, filepath.Join(k8sDir, "overlays", "local"), true)
	want := shutdownExpectation{Budget: "25s", HookSeconds: 0, Grace: defaultGrace}
	if err := checkShutdown(got, want); err != nil {
		t.Fatalf("deploy/k8s/overlays/local breaks the shutdown contract: %v", err)
	}
}

// TestCheckerRejectsBrokenManifests is the negative check. Kustomize has no
// `fail`, so checkShutdown enforces the invariant. Each case builds base plus
// the prestop component, confirms the shipped values pass, breaks one value,
// and expects an error that names the broken property.
func TestCheckerRejectsBrokenManifests(t *testing.T) {
	kubectl := kubectlPath(t)
	k8sDir := resolveK8sDir(t)
	dir := composeOverlay(t, k8sDir, []string{"base"}, []string{"components/prestop"})
	want := shutdownExpectation{Budget: "25s", HookSeconds: defaultPreStop, Grace: defaultGrace}

	cases := []struct {
		name          string
		breakManifest func(t *testing.T, got *shutdownRender)
		wantSubstring string
	}{
		{
			name: "grace-below-budget-plus-sleep",
			breakManifest: func(t *testing.T, got *shutdownRender) {
				grace := int64(30)
				got.deployment.Spec.Template.Spec.TerminationGracePeriodSeconds = &grace
			},
			wantSubstring: "shutdown invariant broken",
		},
		{
			name: "exec-prestop",
			breakManifest: func(t *testing.T, got *shutdownRender) {
				index := mayflydContainerIndex(t, *got)
				container := &got.deployment.Spec.Template.Spec.Containers[index]
				if container.Lifecycle == nil || container.Lifecycle.PreStop == nil {
					t.Fatalf("built manifest has no preStop hook to break")
				}
				container.Lifecycle.PreStop.Exec = map[string]any{"command": []any{"sleep", "5"}}
			},
			wantSubstring: "exec action",
		},
		{
			name: "budget-outside-grace",
			breakManifest: func(t *testing.T, got *shutdownRender) {
				raw := got.config.Data["config.yaml"]
				broken := strings.Replace(raw, "shutdown_budget: 25s", "shutdown_budget: 30s", 1)
				if broken == raw {
					t.Fatalf("config.yaml has no shutdown_budget: 25s to break")
				}
				got.config.Data["config.yaml"] = broken
			},
			wantSubstring: "shutdown invariant broken",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildKustomization(t, kubectl, dir, true)
			if err := checkShutdown(got, want); err != nil {
				t.Fatalf("shipped manifests do not pass the checker: %v", err)
			}
			tc.breakManifest(t, &got)
			err := checkShutdown(got, want)
			if err == nil {
				t.Fatalf("checker accepted a manifest that breaks %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSubstring) {
				t.Errorf("checker error %q does not mention %q", err, tc.wantSubstring)
			}
		})
	}
}

// mayflydContainerIndex returns the index of the mayflyd container in the
// built pod spec.
func mayflydContainerIndex(t *testing.T, got shutdownRender) int {
	t.Helper()
	for index, container := range got.deployment.Spec.Template.Spec.Containers {
		if container.Name == mayflydContainerName {
			return index
		}
	}
	t.Fatalf("Deployment has no %q container", mayflydContainerName)
	return -1
}
