// This file checks the control-plane shutdown contract in the chart: the
// preStop Sleep hook, the termination grace period, and the invariant that the
// stop budget plus the preStop sleep is smaller than the grace period. The
// chart applies the invariant in templates/configmap.yaml with `fail`, so the
// negative cases assert that helm template rejects the values. The hook is
// rendered only on Kubernetes 1.30+, where the native Sleep action is
// default-enabled.

package chart

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// shutdownManifest is the part of one rendered object this check reads.
type shutdownManifest struct {
	Kind     string            `yaml:"kind"`
	Metadata objectMeta        `yaml:"metadata"`
	Data     map[string]string `yaml:"data"`
	Spec     shutdownSpec      `yaml:"spec"`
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

// shutdownHandler holds the actions the chart may render under preStop. The
// check asserts that only sleep is present: the distroless image has no shell
// or sleep binary, so an exec hook would fail at termination time.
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

// serverConfig is the part of the rendered config.yaml the check reads.
type serverConfig struct {
	Server map[string]any `yaml:"server"`
}

const (
	mayflydContainerName = "mayflyd"
	defaultBudget        = 25
	defaultPreStop       = 5
	defaultGrace         = 35
	kubeVersion129       = "1.29.0"
	kubeVersion130       = "1.30.0"
	kubeVersion134       = "1.34.0"
)

// kubeVersionArgs returns helm --kube-version flags for the given version.
func kubeVersionArgs(version string) []string {
	return []string{"--kube-version", version}
}

// renderShutdown runs helm template with the given extra arguments and returns
// the control-plane Deployment and the ConfigMap that holds config.yaml.
func renderShutdown(t *testing.T, helm, dir string, extra ...string) shutdownRender {
	t.Helper()
	args := append([]string{
		"template", "mayfly", dir,
		"--namespace", "mayfly",
		"--set", "existingSecret=chart-test-secrets",
	}, extra...)
	cmd := exec.Command(helm, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}

	var got shutdownRender
	decoder := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var rendered shutdownManifest
		err := decoder.Decode(&rendered)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode rendered manifest: %v", err)
		}
		switch rendered.Kind {
		case "Deployment":
			got.deployment = rendered
		case "ConfigMap":
			if _, ok := rendered.Data["config.yaml"]; ok {
				got.config = rendered
			}
		}
	}
	if got.deployment.Kind == "" {
		t.Fatalf("rendered manifests have no Deployment")
	}
	if got.config.Kind == "" {
		t.Fatalf("rendered manifests have no ConfigMap with config.yaml")
	}
	return got
}

// renderShutdownError runs helm template and returns the error output. It
// fails the test when the render succeeds.
func renderShutdownError(t *testing.T, helm, dir string, extra ...string) string {
	t.Helper()
	args := append([]string{
		"template", "mayfly", dir,
		"--namespace", "mayfly",
		"--set", "existingSecret=chart-test-secrets",
	}, extra...)
	cmd := exec.Command(helm, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err == nil {
		t.Fatalf("helm %s succeeded; the shutdown invariant does not bite", strings.Join(args, " "))
	}
	return stderr.String()
}

// mayflydContainer returns the control-plane container from a rendered pod
// spec.
func mayflydContainer(t *testing.T, deployment shutdownManifest) shutdownContainer {
	t.Helper()
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == mayflydContainerName {
			return container
		}
	}
	t.Fatalf("Deployment has no %q container", mayflydContainerName)
	return shutdownContainer{}
}

// shutdownBudget returns the rendered server.shutdown_budget value.
func shutdownBudget(t *testing.T, config shutdownManifest) string {
	t.Helper()
	raw := config.Data["config.yaml"]
	var parsed serverConfig
	if err := yaml.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("decode rendered config.yaml: %v", err)
	}
	value, ok := parsed.Server["shutdown_budget"]
	if !ok {
		t.Fatalf("rendered config.yaml has no server.shutdown_budget:\n%s", raw)
	}
	return fmt.Sprint(value)
}

// checkShutdown asserts the rendered hook (hookSeconds is 0 when the hook
// must be absent), the grace period, the rendered budget, and the strict
// value invariant.
func checkShutdown(t *testing.T, got shutdownRender, budget, hookSeconds, grace int) {
	t.Helper()
	if hookSeconds < 0 {
		t.Fatalf("test case is invalid: hookSeconds %d", hookSeconds)
	}

	container := mayflydContainer(t, got.deployment)
	if hookSeconds > 0 {
		if container.Lifecycle == nil || container.Lifecycle.PreStop == nil {
			t.Fatalf("%q has no lifecycle.preStop hook; want sleep.seconds=%d", mayflydContainerName, hookSeconds)
		}
		hook := container.Lifecycle.PreStop
		if hook.Sleep == nil {
			t.Fatalf("%q preStop has no native sleep action", mayflydContainerName)
		}
		if hook.Sleep.Seconds != hookSeconds {
			t.Errorf("%q preStop sleep.seconds = %d, want %d", mayflydContainerName, hook.Sleep.Seconds, hookSeconds)
		}
		if hook.Exec != nil || hook.HTTPGet != nil {
			t.Errorf("%q preStop must render the sleep action only, got exec=%v httpGet=%v", mayflydContainerName, hook.Exec, hook.HTTPGet)
		}
	} else if container.Lifecycle != nil {
		t.Errorf("%q renders a lifecycle block; want none: %+v", mayflydContainerName, container.Lifecycle)
	}

	gracePeriod := got.deployment.Spec.Template.Spec.TerminationGracePeriodSeconds
	if gracePeriod == nil {
		t.Errorf("Deployment has no terminationGracePeriodSeconds")
	} else if *gracePeriod != int64(grace) {
		t.Errorf("terminationGracePeriodSeconds = %d, want %d", *gracePeriod, grace)
	}

	if want := fmt.Sprintf("%ds", budget); shutdownBudget(t, got.config) != want {
		t.Errorf("server.shutdown_budget = %q, want %q", shutdownBudget(t, got.config), want)
	}
}

// TestShutdownDefaults asserts the shipped defaults on Kubernetes 1.30: a
// 5 second preStop Sleep hook, a 35 second grace period, and a 25 second
// stop budget.
func TestShutdownDefaults(t *testing.T) {
	helm := helmPath(t)
	dir := resolveChartDir(t)
	got := renderShutdown(t, helm, dir, kubeVersionArgs(kubeVersion130)...)
	checkShutdown(t, got, defaultBudget, defaultPreStop, defaultGrace)
	if defaultBudget+defaultPreStop >= defaultGrace {
		t.Fatalf("defaults break the invariant: %d + %d >= %d", defaultBudget, defaultPreStop, defaultGrace)
	}
}

// TestShutdownDisabled asserts that preStopSleepSeconds=0 omits the lifecycle
// block on Kubernetes 1.34 and keeps the other defaults.
func TestShutdownDisabled(t *testing.T) {
	helm := helmPath(t)
	dir := resolveChartDir(t)
	got := renderShutdown(t, helm, dir, append(kubeVersionArgs(kubeVersion134), "--set", "shutdown.preStopSleepSeconds=0")...)
	checkShutdown(t, got, defaultBudget, 0, defaultGrace)
}

// TestShutdownCustomValues asserts a valid custom set on Kubernetes 1.30: a
// 10 second hook, a 40 second grace period, and a 25 second budget.
func TestShutdownCustomValues(t *testing.T) {
	helm := helmPath(t)
	dir := resolveChartDir(t)
	got := renderShutdown(t, helm, dir, append(kubeVersionArgs(kubeVersion130),
		"--set", "shutdown.preStopSleepSeconds=10",
		"--set", "shutdown.gracePeriodSeconds=40",
		"--set", "shutdown.budgetSeconds=25",
	)...)
	checkShutdown(t, got, 25, 10, 40)
}

// TestShutdownHookGatedByKubeVersion asserts that the hook is omitted on
// Kubernetes 1.27 and 1.29, even with the default 5 second sleep, and is
// present on 1.30 and 1.34. The budget and grace period are unchanged.
func TestShutdownHookGatedByKubeVersion(t *testing.T) {
	helm := helmPath(t)
	dir := resolveChartDir(t)

	cases := []struct {
		version     string
		hookSeconds int
	}{
		{version: "1.27.0", hookSeconds: 0},
		{version: kubeVersion129, hookSeconds: 0},
		{version: kubeVersion130, hookSeconds: defaultPreStop},
		{version: kubeVersion134, hookSeconds: defaultPreStop},
	}

	for _, tc := range cases {
		t.Run(tc.version, func(t *testing.T) {
			got := renderShutdown(t, helm, dir, kubeVersionArgs(tc.version)...)
			checkShutdown(t, got, defaultBudget, tc.hookSeconds, defaultGrace)
		})
	}
}

// TestShutdownInvariantIsRejected is the negative check. Each case renders
// values that break budget + preStop < grace and asserts the chart fails with
// a message that names all three values. The first case is the pre-change
// default pair (budget 25, grace 30) with the new 5 second hook: the sum is not
// strictly smaller than the grace period. The other two cases keep
// preStopSleepSeconds=0 so the original budget < grace check stays covered.
// The fail is unconditional: it still bites on Kubernetes 1.29, where the
// hook is not rendered, and on 1.30, where it is.
func TestShutdownInvariantIsRejected(t *testing.T) {
	helm := helmPath(t)
	dir := resolveChartDir(t)

	cases := []struct {
		name        string
		budget      int
		preStop     int
		grace       int
		wantMessage string
	}{
		{
			name:        "budget-plus-preStop-reaches-grace",
			budget:      25,
			preStop:     5,
			grace:       30,
			wantMessage: "shutdown.budgetSeconds (25) plus shutdown.preStopSleepSeconds (5) must be less than shutdown.gracePeriodSeconds (30)",
		},
		{
			name:        "budget-equals-grace-without-hook",
			budget:      30,
			preStop:     0,
			grace:       30,
			wantMessage: "shutdown.budgetSeconds (30) plus shutdown.preStopSleepSeconds (0) must be less than shutdown.gracePeriodSeconds (30)",
		},
		{
			name:        "budget-exceeds-grace-without-hook",
			budget:      35,
			preStop:     0,
			grace:       30,
			wantMessage: "shutdown.budgetSeconds (35) plus shutdown.preStopSleepSeconds (0) must be less than shutdown.gracePeriodSeconds (30)",
		},
	}

	kubeVersions := []string{kubeVersion129, kubeVersion130}
	for _, tc := range cases {
		for _, version := range kubeVersions {
			t.Run(tc.name+"/k8s-"+version, func(t *testing.T) {
				stderr := renderShutdownError(t, helm, dir, append(kubeVersionArgs(version),
					"--set", fmt.Sprintf("shutdown.budgetSeconds=%d", tc.budget),
					"--set", fmt.Sprintf("shutdown.preStopSleepSeconds=%d", tc.preStop),
					"--set", fmt.Sprintf("shutdown.gracePeriodSeconds=%d", tc.grace),
				)...)
				if !strings.Contains(stderr, tc.wantMessage) {
					t.Errorf("helm template failed without the invariant message %q:\n%s", tc.wantMessage, stderr)
				}
			})
		}
	}
}

// TestShutdownSchemaRejectsNegativeSleep asserts that values.schema.json
// rejects a negative preStopSleepSeconds before the template renders.
func TestShutdownSchemaRejectsNegativeSleep(t *testing.T) {
	helm := helmPath(t)
	dir := resolveChartDir(t)
	stderr := renderShutdownError(t, helm, dir, "--set", "shutdown.preStopSleepSeconds=-1")
	if !strings.Contains(stderr, "preStopSleepSeconds") {
		t.Errorf("helm template rejected a negative preStopSleepSeconds without naming the value:\n%s", stderr)
	}
}
