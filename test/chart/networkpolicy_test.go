// This file checks the optional control-plane NetworkPolicy. With
// networkPolicy.controlPlane.enabled the chart renders one policy that admits
// the API port from session pods, the ingress controller, and extra peers, and
// the separate metrics port from the named scrape peers. With the value off
// (the default), the chart renders no control-plane NetworkPolicy and leaves
// session and plugin policies to the control plane.
package chart

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const controlPlaneComponent = "control-plane"

// netpolPeer is one NetworkPolicyPeer in a rendered ingress rule.
type netpolPeer struct {
	PodSelector       *labelSelector `yaml:"podSelector"`
	NamespaceSelector *labelSelector `yaml:"namespaceSelector"`
	IPBlock           *ipBlock       `yaml:"ipBlock"`
}

type labelSelector struct {
	MatchLabels map[string]string `yaml:"matchLabels"`
}

type ipBlock struct {
	CIDR   string   `yaml:"cidr"`
	Except []string `yaml:"except"`
}

// netpolPort is one port a rule admits.
type netpolPort struct {
	Protocol string `yaml:"protocol"`
	Port     int32  `yaml:"port"`
}

type netpolRule struct {
	From  []netpolPeer `yaml:"from"`
	Ports []netpolPort `yaml:"ports"`
}

type netpolSpec struct {
	PodSelector labelSelector `yaml:"podSelector"`
	PolicyTypes []string      `yaml:"policyTypes"`
	Ingress     []netpolRule  `yaml:"ingress"`
	Egress      []netpolRule  `yaml:"egress"`
}

// netpolManifest is the part of a rendered NetworkPolicy this check reads.
type netpolManifest struct {
	Kind     string     `yaml:"kind"`
	Metadata objectMeta `yaml:"metadata"`
	Spec     netpolSpec `yaml:"spec"`
}

// renderControlPlanePolicies runs helm template with the extra flags and
// returns the rendered control-plane NetworkPolicies and the total count of
// rendered objects. A policy belongs to the control plane when its selector
// asks for the control-plane component label; session and plugin policies
// never do.
func renderControlPlanePolicies(t *testing.T, extra ...string) (policies []netpolManifest, objects int) {
	t.Helper()
	helm := helmPath(t)
	dir := resolveChartDir(t)
	args := []string{
		"template", "mayfly", dir,
		"--namespace", "mayfly",
		"--set", "existingSecret=chart-test-secrets",
	}
	args = append(args, extra...)
	for _, manifest := range decodeRawManifests(t, renderRaw(t, helm, args)) {
		objects++
		if manifest["kind"] != "NetworkPolicy" {
			continue
		}
		var policy netpolManifest
		decodeInto(t, manifest, &policy)
		if policy.Spec.PodSelector.MatchLabels["app.kubernetes.io/component"] == controlPlaneComponent {
			policies = append(policies, policy)
		}
	}
	return policies, objects
}

// renderRaw runs helm template and returns its standard output.
func renderRaw(t *testing.T, helm string, args []string) []byte {
	t.Helper()
	cmd := exec.Command(helm, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return out
}

// renderRawError runs helm template and returns the error output. The chart
// must reject the values, so a successful render fails the test.
func renderRawError(t *testing.T, extra ...string) string {
	t.Helper()
	helm := helmPath(t)
	dir := resolveChartDir(t)
	args := append([]string{
		"template", "mayfly", dir,
		"--namespace", "mayfly",
		"--set", "existingSecret=chart-test-secrets",
	}, extra...)
	cmd := exec.Command(helm, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err == nil {
		t.Fatalf("helm %s succeeded; the chart must reject these values", strings.Join(args, " "))
	}
	return stderr.String()
}

// decodeRawManifests decodes every document into a generic object so this
// file can read any kind and then re-decode the ones it cares about.
func decodeRawManifests(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var out []map[string]any
	for {
		var rendered map[string]any
		err := decoder.Decode(&rendered)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode rendered manifest: %v", err)
		}
		if rendered == nil {
			continue
		}
		out = append(out, rendered)
	}
	return out
}

// decodeInto copies one generic document into a typed manifest.
func decodeInto(t *testing.T, from map[string]any, into any) {
	t.Helper()
	raw, err := yaml.Marshal(from)
	if err != nil {
		t.Fatalf("re-encode rendered manifest: %v", err)
	}
	if err := yaml.Unmarshal(raw, into); err != nil {
		t.Fatalf("decode rendered manifest: %v", err)
	}
}

// peerKey renders a peer as a stable string, so a check can compare the set of
// admitted peers without depending on their order.
func peerKey(p netpolPeer) string {
	var parts []string
	if p.NamespaceSelector != nil {
		parts = append(parts, "ns="+labelsKey(p.NamespaceSelector.MatchLabels))
	}
	if p.PodSelector != nil {
		parts = append(parts, "pod="+labelsKey(p.PodSelector.MatchLabels))
	}
	if p.IPBlock != nil {
		parts = append(parts, "cidr="+p.IPBlock.CIDR+" except="+strings.Join(p.IPBlock.Except, ","))
	}
	return strings.Join(parts, " ")
}

func labelsKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k+"="+labels[k])
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// rulePeers returns the sorted peer keys of every ingress rule that admits
// port.
func rulePeers(spec netpolSpec, port int32) []string {
	var out []string
	for _, rule := range spec.Ingress {
		if !admitsPort(rule, port) {
			continue
		}
		for _, peer := range rule.From {
			out = append(out, peerKey(peer))
		}
	}
	sort.Strings(out)
	return out
}

func admitsPort(rule netpolRule, port int32) bool {
	for _, p := range rule.Ports {
		if p.Protocol == "TCP" && p.Port == port {
			return true
		}
	}
	return false
}

// TestControlPlaneNetworkPolicyOffByDefault proves the chart renders no
// control-plane NetworkPolicy with the value off, including the default
// values with nothing set.
func TestControlPlaneNetworkPolicyOffByDefault(t *testing.T) {
	policies, objects := renderControlPlanePolicies(t)
	if len(policies) != 0 {
		t.Fatalf("default render has %d control-plane NetworkPolicies, want 0", len(policies))
	}
	if objects == 0 {
		t.Fatal("the default render is empty")
	}

	policies, _ = renderControlPlanePolicies(t, "--set", "networkPolicy.controlPlane.enabled=false")
	if len(policies) != 0 {
		t.Fatalf("networkPolicy.controlPlane.enabled=false renders %d control-plane NetworkPolicies, want 0", len(policies))
	}
}

// TestControlPlaneNetworkPolicyDefaultRenderHasNoPolicy proves the chart adds
// no NetworkPolicy of any kind by default: session and plugin policies stay in
// the control plane.
func TestControlPlaneNetworkPolicyDefaultRenderHasNoPolicy(t *testing.T) {
	helm := helmPath(t)
	dir := resolveChartDir(t)
	args := []string{
		"template", "mayfly", dir,
		"--namespace", "mayfly",
		"--set", "existingSecret=chart-test-secrets",
	}
	for _, manifest := range decodeRawManifests(t, renderRaw(t, helm, args)) {
		if manifest["kind"] == "NetworkPolicy" {
			t.Fatalf("default render has NetworkPolicy %v; the chart creates none", manifest["metadata"])
		}
	}
}

// TestControlPlaneNetworkPolicyAdmits checks the policy that the value on
// renders: one policy, the control-plane pod selected, ingress only, and the
// API port admitted from the ingress controller and session pods.
func TestControlPlaneNetworkPolicyAdmits(t *testing.T) {
	policies, _ := renderControlPlanePolicies(t,
		"--set", "networkPolicy.controlPlane.enabled=true",
		"--set", "networkPolicy.controlPlane.ingressController.enabled=true",
	)
	if len(policies) != 1 {
		t.Fatalf("rendered %d control-plane NetworkPolicies, want 1", len(policies))
	}
	policy := policies[0]
	if got := policy.Spec.PolicyTypes; len(got) != 1 || got[0] != "Ingress" {
		t.Fatalf("policyTypes = %v, want [Ingress]", got)
	}
	if len(policy.Spec.Egress) != 0 {
		t.Fatalf("policy has %d egress rules; it must not restrict control-plane egress", len(policy.Spec.Egress))
	}

	want := []string{
		"ns=kubernetes.io/metadata.name=mayfly pod=app.kubernetes.io/name=mayfly-agent,mayfly.io/managed=true",
		"ns=kubernetes.io/metadata.name=ingress-nginx pod=app.kubernetes.io/name=ingress-nginx",
	}
	sort.Strings(want)
	if got := rulePeers(policy.Spec, 8080); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("API port peers:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// controlPlaneIngressPeer returns the generic peer object whose podSelector
// matchLabels carry app=app inside a rule of the control-plane policy that
// admits port. The generic decode keeps a rendered null as a present key with a
// nil value, so a check can tell an omitted selector from a rendered null or
// empty one.
func controlPlaneIngressPeer(t *testing.T, documents []map[string]any, port int, app string) map[string]any {
	t.Helper()
	for _, document := range documents {
		if document["kind"] != "NetworkPolicy" {
			continue
		}
		spec, _ := document["spec"].(map[string]any)
		selector, _ := spec["podSelector"].(map[string]any)
		labels, _ := selector["matchLabels"].(map[string]any)
		if labels["app.kubernetes.io/component"] != controlPlaneComponent {
			continue
		}
		rules, _ := spec["ingress"].([]any)
		for _, ruleItem := range rules {
			rule, _ := ruleItem.(map[string]any)
			if !admitsGenericPort(rule["ports"], port) {
				continue
			}
			peers, _ := rule["from"].([]any)
			for _, peerItem := range peers {
				peer, _ := peerItem.(map[string]any)
				podSelector, _ := peer["podSelector"].(map[string]any)
				matchLabels, _ := podSelector["matchLabels"].(map[string]any)
				if matchLabels["app"] == app {
					return peer
				}
			}
		}
	}
	t.Fatalf("no control-plane ingress peer with podSelector app=%s on port %d", app, port)
	return nil
}

// admitsGenericPort reports whether a generic decoded ports list admits port.
func admitsGenericPort(ports any, port int) bool {
	list, _ := ports.([]any)
	for _, item := range list {
		entry, _ := item.(map[string]any)
		if entry["protocol"] != "TCP" {
			continue
		}
		if value, ok := entry["port"].(int); ok && value == port {
			return true
		}
	}
	return false
}

// TestControlPlaneNetworkPolicyIngressControllerPodOnlyPeer checks that an
// ingress controller peer with only a podSelector renders that podSelector and
// no namespaceSelector key. An empty selector admits every namespace, so the
// chart must omit the key rather than render it empty or null.
// Helm merges set objects over chart defaults, so a null key is the only CLI
// input that clears the default namespaceSelector; the template then treats
// null and {} alike because both are falsy.
func TestControlPlaneNetworkPolicyIngressControllerPodOnlyPeer(t *testing.T) {
	cases := map[string][]string{
		"namespaceSelector null": {
			"--set", "networkPolicy.controlPlane.ingressController.namespaceSelector=null",
			"--set", "networkPolicy.controlPlane.ingressController.podSelector.matchLabels.app=ingress-controller",
		},
		"namespaceSelector null inside the peer object": {
			"--set-json", `networkPolicy.controlPlane.ingressController={"enabled":true,"namespaceSelector":null,"podSelector":{"matchLabels":{"app":"ingress-controller"}}}`,
		},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			helm := helmPath(t)
			dir := resolveChartDir(t)
			args := append([]string{
				"template", "mayfly", dir,
				"--namespace", "mayfly",
				"--set", "existingSecret=chart-test-secrets",
				"--set", "networkPolicy.controlPlane.enabled=true",
				"--set", "networkPolicy.controlPlane.ingressController.enabled=true",
			}, extra...)
			documents := decodeRawManifests(t, renderRaw(t, helm, args))
			peer := controlPlaneIngressPeer(t, documents, 8080, "ingress-controller")
			if podSelector, _ := peer["podSelector"].(map[string]any); podSelector == nil {
				t.Fatalf("peer %v has no podSelector", peer)
			}
			if value, present := peer["namespaceSelector"]; present {
				t.Fatalf("peer renders namespaceSelector %v; only podSelector was set, and an empty selector admits every namespace", value)
			}
		})
	}
}

// TestControlPlaneNetworkPolicyExtraPeers checks that apiPeers and
// metricsPeers render on their own ports, that a metrics peer needs a separate
// metrics listener, and that a metrics peer is not admitted to the API port.
func TestControlPlaneNetworkPolicyExtraPeers(t *testing.T) {
	t.Run("metric peers need a separate listener", func(t *testing.T) {
		stderr := renderRawError(t,
			"--set", "networkPolicy.controlPlane.enabled=true",
			"--set", "networkPolicy.controlPlane.metricsPeers[0].namespaceSelector.matchLabels.kubernetes\\.io/metadata\\.name=monitoring",
		)
		if !strings.Contains(stderr, "metricsPeers needs a metrics listener") {
			t.Fatalf("helm template error does not name the metrics requirement:\n%s", stderr)
		}
	})

	t.Run("separate metrics address needs metric peers", func(t *testing.T) {
		stderr := renderRawError(t,
			"--set", "networkPolicy.controlPlane.enabled=true",
			"--set", "metrics.address=:9090",
		)
		if !strings.Contains(stderr, "needs networkPolicy.controlPlane.metricsPeers") {
			t.Fatalf("helm template error does not name the missing metric peers:\n%s", stderr)
		}
	})

	t.Run("extra peers render", func(t *testing.T) {
		policies, _ := renderControlPlanePolicies(t,
			"--set", "networkPolicy.controlPlane.enabled=true",
			"--set", "networkPolicy.controlPlane.ingressController.enabled=true",
			"--set", "networkPolicy.controlPlane.apiPeers[0].namespaceSelector.matchLabels.kubernetes\\.io/metadata\\.name=ops",
			"--set", "networkPolicy.controlPlane.apiPeers[0].podSelector.matchLabels.app=console",
			"--set", "networkPolicy.controlPlane.apiPeers[1].ipBlock.cidr=10.0.0.0/8",
			"--set", "metrics.address=:9090",
			"--set", "networkPolicy.controlPlane.metricsPeers[0].namespaceSelector.matchLabels.kubernetes\\.io/metadata\\.name=monitoring",
			"--set", "networkPolicy.controlPlane.metricsPeers[0].podSelector.matchLabels.app=prometheus",
		)
		if len(policies) != 1 {
			t.Fatalf("rendered %d control-plane NetworkPolicies, want 1", len(policies))
		}
		spec := policies[0].Spec

		wantAPI := []string{
			"cidr=10.0.0.0/8 except=",
			"ns=kubernetes.io/metadata.name=mayfly pod=app.kubernetes.io/name=mayfly-agent,mayfly.io/managed=true",
			"ns=kubernetes.io/metadata.name=ingress-nginx pod=app.kubernetes.io/name=ingress-nginx",
			"ns=kubernetes.io/metadata.name=ops pod=app=console",
		}
		sort.Strings(wantAPI)
		if got := rulePeers(spec, 8080); strings.Join(got, "\n") != strings.Join(wantAPI, "\n") {
			t.Fatalf("API port peers:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantAPI, "\n"))
		}
		wantMetrics := []string{"ns=kubernetes.io/metadata.name=monitoring pod=app=prometheus"}
		if got := rulePeers(spec, 9090); strings.Join(got, "\n") != strings.Join(wantMetrics, "\n") {
			t.Fatalf("metrics port peers:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantMetrics, "\n"))
		}
		for _, peer := range rulePeers(spec, 8080) {
			if strings.Contains(peer, "monitoring") {
				t.Fatalf("metric peer %q was admitted to the API port", peer)
			}
		}
	})
}

// TestControlPlaneNetworkPolicyGuards proves the chart refuses values that
// would render a policy closing traffic the release needs.
func TestControlPlaneNetworkPolicyGuards(t *testing.T) {
	t.Run("ingress needs an ingress controller peer", func(t *testing.T) {
		stderr := renderRawError(t,
			"--set", "networkPolicy.controlPlane.enabled=true",
			"--set", "ingress.enabled=true",
			"--set", "ingress.className=nginx",
		)
		if !strings.Contains(stderr, "needs networkPolicy.controlPlane.ingressController") {
			t.Fatalf("helm template error does not name the ingress controller requirement:\n%s", stderr)
		}
	})

	t.Run("an empty API peer is rejected", func(t *testing.T) {
		stderr := renderRawError(t,
			"--set", "networkPolicy.controlPlane.enabled=true",
			"--set-json", `networkPolicy.controlPlane.apiPeers=[{}]`,
		)
		if !strings.Contains(stderr, "apiPeers[0] is empty") {
			t.Fatalf("helm template error does not name the empty peer:\n%s", stderr)
		}
	})

	t.Run("an enabled controller needs a selector", func(t *testing.T) {
		stderr := renderRawError(t,
			"--set", "networkPolicy.controlPlane.enabled=true",
			"--set", "networkPolicy.controlPlane.ingressController.enabled=true",
			"--set", "networkPolicy.controlPlane.ingressController.namespaceSelector=null",
			"--set", "networkPolicy.controlPlane.ingressController.podSelector=null",
		)
		if !strings.Contains(stderr, "needs a namespaceSelector or a podSelector") {
			t.Fatalf("helm template error does not name the selector requirement:\n%s", stderr)
		}
	})
}

// TestControlPlaneNetworkPolicySessionNamespace checks that session pod
// admission follows config.sessions.namespace, not the release namespace.
func TestControlPlaneNetworkPolicySessionNamespace(t *testing.T) {
	policies, _ := renderControlPlanePolicies(t,
		"--set", "networkPolicy.controlPlane.enabled=true",
		"--set-string", "config.sessions.namespace=mayfly-sessions",
	)
	if len(policies) != 1 {
		t.Fatalf("rendered %d control-plane NetworkPolicies, want 1", len(policies))
	}
	peers := rulePeers(policies[0].Spec, 8080)
	want := "ns=kubernetes.io/metadata.name=mayfly-sessions pod=app.kubernetes.io/name=mayfly-agent,mayfly.io/managed=true"
	if len(peers) != 1 || peers[0] != want {
		t.Fatalf("API port peers = %v, want [%s]", peers, fmt.Sprint(want))
	}
}
