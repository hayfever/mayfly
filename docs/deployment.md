# Deployment

## k3d (included)

Requirements: Docker, k3d, kubectl, jq, openssl, Go 1.26+.

```bash
./hack/k3d-up.sh
```

The script:

1. Builds `mayflyd:dev`, `mayfly-agent:dev`, `mayfly-llmstub:dev`, `mayfly-mcpstub:dev`.
2. Creates the `mayfly` k3d cluster from [deploy/k3d.yaml](../deploy/k3d.yaml) if absent. k3s enforces NetworkPolicy; the cluster publishes NodePort 30080 as host port 8080.
3. Imports the images into every k3d node and verifies each one, retrying missing images up to three times with backoff.
4. Creates the `mayfly` namespace and the `mayfly-secrets` Secret with an API token and webhook secret.
5. Applies the local overlay and waits for rollouts.

The overlay includes deterministic LLM and MCP stubs and an example agent manifest. Remove the stubs and point `llm.base_url` at a real provider for normal use.

Agent manifests are mounted from the `mayfly-agents` ConfigMap at `/etc/mayfly-agents`. The local overlay generates that ConfigMap from `examples/agents/triage.yaml`, so `make cluster-up` and `make deploy` replace it every time.

Put your own bundles, such as page-watch, in the `mayfly-bundles` ConfigMap instead. It is mounted at `/etc/mayfly-bundles`, the second `agents.dirs` entry. No overlay or chart creates it, and the volume is optional, so a redeploy leaves it alone and a cluster without it still starts:

```bash
kubectl -n mayfly create configmap mayfly-bundles \
  --from-file=page-watch.yaml --from-file=page-watch-sources.yaml \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n mayfly rollout restart deployment/mayflyd
```

Bundles load at startup, so restart mayflyd after you change the ConfigMap. With Helm, the ConfigMap is `<chart fullname>-bundles` by default: `mayfly-bundles` for a release named `mayfly`, or `<release>-mayfly-bundles` when the release name does not contain `mayfly`. Set `agents.bundlesConfigMap` to use another name.

To add a harness, build it into the agent image at `/opt/mayfly/harnesses/<name>` and declare `harness: <name>` in the manifest. The image entrypoint is `/usr/local/bin/mayfly-harness`; it falls back to `/usr/local/bin/mayfly-agent` when no harness is selected. No per-agent image is required.

The base config lists `/etc/mayfly-agents` and `/etc/mayfly-bundles` in `agents.dirs`, and both ConfigMap volumes are optional. The local overlay also generates `mayfly-agents` with one example agent.

The k3d config publishes the API on `127.0.0.1:8080` only. The local overlay turns on `allow_shell` and unsigned webhooks, so do not bind it to other interfaces.

Delete the cluster:

```bash
make cluster-down
```

To check a cluster before relying on it, run the end-to-end suite against it. It installs into its own namespace and removes itself afterwards. See [testing.md](testing.md#against-a-real-cluster).

## Helm

`1.0.0-rc.7` is the current release. A tagged release publishes `ghcr.io/hayfever/mayflyd`, `ghcr.io/hayfever/mayfly-agent`, and the chart at `oci://ghcr.io/hayfever/charts/mayfly`. The packages are public, so Helm and Docker pull them anonymously. Install the published chart:

```bash
kubectl create namespace mayfly
kubectl -n mayfly create secret generic mayfly-secrets \
  --from-literal=MAYFLY_API_TOKEN="$(openssl rand -hex 24)" \
  --from-literal=MAYFLY_WEBHOOK_SECRET="$(openssl rand -hex 24)" \
  --from-literal=OPENAI_API_KEY="sk-..."

helm install mayfly oci://ghcr.io/hayfever/charts/mayfly \
  --version 1.0.0-rc.7 \
  --namespace mayfly \
  --set existingSecret=mayfly-secrets \
  --set config.server.public_url=https://mayfly.example.com
```

### Verify a release

All three artifacts are signed by digest with the release workflow identity. Resolve the tag first, then verify; a tag can move and a digest cannot:

```bash
digest="$(crane digest ghcr.io/hayfever/mayflyd:1.0.0-rc.7)"
cosign verify \
  --certificate-identity https://github.com/hayfever/mayfly/.github/workflows/release.yml@refs/tags/v1.0.0-rc.7 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghcr.io/hayfever/mayflyd@${digest}"

digest="$(crane digest ghcr.io/hayfever/mayfly-agent:1.0.0-rc.7)"
cosign verify \
  --certificate-identity https://github.com/hayfever/mayfly/.github/workflows/release.yml@refs/tags/v1.0.0-rc.7 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghcr.io/hayfever/mayfly-agent@${digest}"

digest="$(crane digest ghcr.io/hayfever/charts/mayfly:1.0.0-rc.7)"
cosign verify \
  --certificate-identity https://github.com/hayfever/mayfly/.github/workflows/release.yml@refs/tags/v1.0.0-rc.7 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghcr.io/hayfever/charts/mayfly@${digest}"
```

Each command must print the workflow identity and the tag. The OIDC issuer is the only trust anchor; there is no public key to fetch. Both images also carry BuildKit SBOM and provenance attestations. Verify those with the same identity flags and `cosign verify-attestation --type slsaprovenance`. See [release.md](release.md#verify-a-published-release).

### Install from a checkout

To install from a checkout, build the images, import them into the cluster, and set the image names and tags:

```bash
make image
k3d image import --cluster mayfly mayflyd:dev mayfly-agent:dev

kubectl create namespace mayfly
kubectl -n mayfly create secret generic mayfly-secrets \
  --from-literal=MAYFLY_API_TOKEN="$(openssl rand -hex 24)" \
  --from-literal=MAYFLY_WEBHOOK_SECRET="$(openssl rand -hex 24)" \
  --from-literal=OPENAI_API_KEY="sk-..."

helm install mayfly deploy/helm/mayfly \
  --namespace mayfly \
  --set existingSecret=mayfly-secrets \
  --set image.repository=mayflyd \
  --set image.tag=dev \
  --set agentImage.repository=mayfly-agent \
  --set agentImage.tag=dev \
  --set config.server.public_url=https://mayfly.example.com
```

The chart creates the control-plane and agent ServiceAccounts, RBAC, ConfigMaps for skills and agent manifests, Service, optional Ingress, and optional LiteLLM deployment. Set `image.digest` and `agentImage.digest` for immutable images and `imagePullSecrets` for private registries. See [../deploy/helm/mayfly/README.md](../deploy/helm/mayfly/README.md).

Service plugins need `config.plugins.namespace`. When it is empty it follows `config.sessions.namespace`. Set `config.agents.allowed_images` to allow the plugin images, and `config.plugins.audit_path` when you want the call audit on the control-plane volume. Inline and sidecar plugins need no extra RBAC: their objects are part of the session pod.

### RBAC per namespace

The chart renders a Role and RoleBinding only where the control plane creates
or removes Kubernetes objects. Both objects use the chart fullname (`mayfly`
for a release named `mayfly`). Every RoleBinding binds the control-plane
ServiceAccount, which stays in the release namespace.

| Namespace | Resource (API group) | Verbs | Go call site |
|---|---|---|---|
| sessions | pods | create, get, list, watch, delete | `k8s.Client.CreateSession`, `DeletePod`, `DeleteSession`, `SessionPods`, `GetPod` |
| sessions | pods/log | get | `k8s.Client.Logs` |
| sessions | secrets | create, get, list, update, delete | `CreateSession`, `DeleteSession`, `OrphanSessions`, `GarbageCollect`, `SessionKeys` |
| sessions | configmaps | create, get, list, delete | `CreateSession`, `DeleteSession`, `OrphanSessions`, `GarbageCollect`, `SessionConfig` |
| sessions | persistentvolumeclaims | create, get, list, delete | `CreateSession`, `DeleteSession`, `OrphanSessions`, `GarbageCollect` |
| sessions | services | create, get, list, update, delete | plugin reconciler, only when the plugins namespace is the sessions namespace |
| sessions | deployments (apps) | create, get, list, update, delete | plugin reconciler, only when the plugins namespace is the sessions namespace |
| sessions | networkpolicies (networking.k8s.io) | create, get, list, update, delete | `CreateSession`, `DeleteSession`, `GarbageCollect` |
| plugins | secrets | create, get, list, update, delete | `EnsurePluginSecret`, `DeletePluginObjects`, `PluginObjectNames`, `PluginGatewayKey` |
| plugins | services | create, get, list, update, delete | `ApplyPluginObjects`, `DeletePluginObjects`, `PluginObjectNames` |
| plugins | deployments (apps) | create, get, list, update, delete | `ApplyPluginObjects`, `DeletePluginObjects`, `PluginObjectNames` |
| plugins | networkpolicies (networking.k8s.io) | create, get, list, update, delete | `ApplyPluginObjects`, `DeletePluginObjects`, `PluginObjectNames` |

The call sites are in [internal/k8s/client.go](../internal/k8s/client.go).
`sessions` is `config.sessions.namespace`, or the release namespace when that
value is empty. `plugins` is `config.plugins.namespace`, or the sessions
namespace when that value is empty. The chart renders the plugin Role only
when the plugins namespace differs from the sessions namespace. When all three
namespaces are the same, one Role and one RoleBinding grant the whole set.
When the plugins namespace differs, the plugin Role holds the services and
deployments grants and the session Role omits them.

The session Role also grants `watch` on pods. The control plane polls with
`list` and does not watch pods; the verb is retained from earlier chart
releases so an upgrade does not reduce the default grant.

The chart does not render a Role in the release namespace unless the release
namespace is also the sessions or plugins namespace. The control plane reads
its own Secret and ConfigMap as mounted files, not through the Kubernetes API.

The chart does not create namespaces. Create the sessions and plugins
namespaces before you install or upgrade a release that points at them:

```bash
kubectl create namespace mayfly-sessions
kubectl create namespace mayfly-plugins
```

To check the rendered grant for a separate sessions namespace:

```bash
kubectl -n mayfly-sessions get role,rolebinding mayfly -o yaml
```

To check the grant end to end, install with the separate namespace and create
one session. The session objects appear in `mayfly-sessions`:

```bash
kubectl create namespace mayfly-sessions
helm upgrade --install mayfly deploy/helm/mayfly -n mayfly \
  --set existingSecret=mayfly-secrets \
  --set config.sessions.namespace=mayfly-sessions

kubectl -n mayfly port-forward svc/mayfly 8080:8080 &
token="$(kubectl -n mayfly get secret mayfly-secrets -o jsonpath='{.data.MAYFLY_API_TOKEN}' | base64 -d)"
curl -sS -X POST http://localhost:8080/api/v1/sessions \
  -H "Authorization: Bearer $token" -H 'Content-Type: application/json' \
  -d '{"prompt":"check RBAC"}'
kubectl -n mayfly-sessions get pods -l mayfly.io/managed=true
```

A 403 from the session create request means the Role and RoleBinding are
missing from the sessions namespace. Check that the release namespace, the
sessions namespace, and the plugins namespace in the values match the
namespaces you created.

### Control-plane NetworkPolicy (optional)

By default the chart leaves the control plane open to your cluster network.
Every request still presents a bearer token. To restrict which pods can reach
`mayflyd`, set `networkPolicy.controlPlane.enabled=true`. The default is
`false`, because a cluster without a policy-enforcing CNI would start to drop
traffic after an upgrade.

```yaml
networkPolicy:
  controlPlane:
    enabled: true
    ingressController:
      enabled: true
      namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: ingress-nginx
      podSelector:
        matchLabels:
          app.kubernetes.io/name: ingress-nginx
    # Operators and admin networks, one NetworkPolicyPeer each.
    apiPeers:
      - ipBlock:
          cidr: 10.20.0.0/16
    # Prometheus pods, when metrics live on their own port.
    metricsPeers:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: monitoring
        podSelector:
          matchLabels:
            app.kubernetes.io/name: prometheus
```

The chart renders one `NetworkPolicy` named after the release, selecting the
control-plane pod. It has `policyTypes: [Ingress]` and never restricts egress.

The API port, `service.port`, admits three sets of peers:

- Session pods in `config.sessions.namespace`, selected by
  `app.kubernetes.io/name=mayfly-agent` and `mayfly.io/managed=true`.
- The ingress controller in `networkPolicy.controlPlane.ingressController`.
- Each `apiPeers` entry.

The separate metrics port, `metrics.port`, admits each `metricsPeers` entry and
nothing else. It renders only with `metrics.enabled` and `metrics.address`. When
metrics stay on the main port, add the Prometheus pods to `apiPeers` instead.

The session rule uses the same pod labels that `internal/k8s/spec.go` puts on
each session pod. Session policy is unchanged: the chart renders no policy
except this one, and the control plane keeps creating one policy per session.

Kubelet readiness and liveness probes come from the node address, not from a
pod. The policy does not block them.

The chart fails the render instead of closing traffic silently:

- `ingress.enabled=true` with `networkPolicy.controlPlane.enabled=true` needs
  `networkPolicy.controlPlane.ingressController`, because the API would be
  unreachable from outside otherwise.
- An enabled ingress controller peer, and every `apiPeers` or `metricsPeers`
  entry, needs a pod selector, a namespace selector, or an IP block, because an
  empty peer admits every pod in the cluster.
- `metricsPeers` needs `metrics.enabled` and `metrics.address`, because the
  chart renders a metrics port only when it has a listener of its own.
- A separate `metrics.address` with the control-plane policy needs
  `metricsPeers`, because no other rule admits that port.

The CNI must enforce NetworkPolicy. k3s with kube-router, Calico, Cilium, and
Antrea do. Verify with the isolation test in [testing.md](testing.md#against-a-real-cluster),
then check the rendered policy:

```bash
helm template mayfly deploy/helm/mayfly -n mayfly \
  --set existingSecret=mayfly-secrets \
  --set networkPolicy.controlPlane.enabled=true \
  --set networkPolicy.controlPlane.ingressController.enabled=true \
  --show-only templates/networkpolicy.yaml
```

## Real cluster with Kustomize

1. Build and push images:

```bash
docker build --target mayflyd -t registry.example.com/mayflyd:v1.0.0-rc.7 .
docker build --target mayfly-agent -t registry.example.com/mayfly-agent:v1.0.0-rc.7 .
docker push registry.example.com/mayflyd:v1.0.0-rc.7
docker push registry.example.com/mayfly-agent:v1.0.0-rc.7
```

2. Edit the base manifests or overlay:

- `deployment.yaml`: control-plane image and optional agent ConfigMap mount.
- `configmap.yaml`: `runtime.image`, `server.public_url`, `server.internal_url`, LLM, MCP, agents, plugins, triggers, artifact store.
- `serviceaccount.yaml` / `rbac.yaml`: namespace and permissions if you do not use `mayfly`.
- `service.yaml`: use `ClusterIP` or `LoadBalancer` behind your ingress; NodePort is for the demo.

Kustomize builds must allow skill files outside the overlay directory:

```bash
kubectl kustomize --load-restrictor=LoadRestrictionsNone deploy/k8s/overlays/local | kubectl apply -f -
```

For a real cluster, create your own overlay with your images, config, and skills. Keep `--load-restrictor=LoadRestrictionsNone` if skills live outside the overlay.

On Kubernetes 1.30 or later, add the optional drain component to your overlay. The component adds a 5 second native preStop Sleep hook to the control plane:

```yaml
components:
  - ../../components/prestop   # adjust the path to your overlay
```

The base manifests set a 35 second termination grace period and a `25s` shutdown budget. The component is optional because the native `Sleep` action needs Kubernetes 1.30 or later. See [Shutdown](#shutdown).

3. Create the secret. The control plane reads these by environment name:

```bash
kubectl -n mayfly create secret generic mayfly-secrets \
  --from-literal=MAYFLY_API_TOKEN="$(openssl rand -hex 24)" \
  --from-literal=MAYFLY_WEBHOOK_SECRET="$(openssl rand -hex 24)" \
  --from-literal=OPENAI_API_KEY="sk-..." \
  --from-literal=S3_ACCESS_KEY="..." \
  --from-literal=S3_SECRET_KEY="..." \
  --from-literal=GITHUB_MCP_TOKEN="..."
```

Use `envFrom` for additional variables or add them to the Deployment. Do not put credentials in `mayfly-config`.

4. Set `server.public_url` to the externally reachable URL, and `server.internal_url` to the in-cluster Service URL. Attach tickets and session links use `public_url`; session pods use `internal_url`.

5. Expose the API through an ingress with TLS and authentication. The default API token has the admin scope and is not a substitute for SSO. Prefer named tokens with narrow scopes.

## S3-compatible artifacts

```yaml
artifacts:
  store: s3
  s3:
    endpoint: https://s3.us-east-1.amazonaws.com
    region: us-east-1
    bucket: mayfly-artifacts
    access_key_env: S3_ACCESS_KEY
    secret_key_env: S3_SECRET_KEY
    path_style: false
    prefix: prod
  max_bytes: 268435456
```

For MinIO:

```yaml
    endpoint: http://minio.minio.svc.cluster.local:9000
    path_style: true
```

On AWS with a service-account role, omit the key variables and let the SDK use the pod's IAM role:

```yaml
artifacts:
  store: s3
  s3:
    region: us-east-1
    bucket: mayfly-artifacts
    prefix: prod
```

The control plane then picks up web identity (`IRSA`), ECS task role, or instance metadata. `access_key_env` and `secret_key_env` must be set together or left empty; one alone is a startup error. The role needs `s3:GetObject` and `s3:PutObject` on the prefix. `/readyz` does not call the store, so a bucket outage does not remove the replica from the Service and does not drop live sessions.

For GCS interoperability, use the GCS XML endpoint and HMAC keys. Native GCS JSON API support requires a new `artifact.Store`.

The control plane writes and reads bundles. Session pods never receive storage credentials. Downloads still work through `GET /api/v1/sessions/{id}/artifact`; the API streams from the store.

## Queue

Webhooks are accepted into a queue before a pod exists. Choose the backend by what you already operate:

- `bbolt` (chart default): one file at `/var/lib/mayfly/queue.db`. Control-plane persistence is on by default, so the file survives pod replacement. Turning it off is only reasonable with the `redis` queue and a throwaway control plane:

  ```bash
  helm upgrade mayfly deploy/helm/mayfly --set persistence.enabled=false
  ```

  One replica only: bbolt locks the file.
- `redis`: any Redis-protocol service, including Valkey, ElastiCache, Memorystore, Azure Managed Redis, and Upstash. Set `queue.backend=redis` and `queue.redis.url`, and keep the cache non-evicting with AOF enabled. This is the option that allows more than one replica later.

The `memory` backend loses accepted work on restart. Use it only for development.

A job that exhausts `queue.max_attempts` is buried. List it with `GET /api/v1/queue/dead`, inspect it with `GET /api/v1/queue/jobs/{id}`, then retry (`POST /api/v1/queue/dead/{id}/retry`) or delete it. Buried jobs are kept until you act; size the queue volume or cache for that. Completed jobs keep a session link for `queue.tombstone_ttl`.

The turn journal (`journal.bbolt.path`, default `/var/lib/mayfly/journal.db`) shares the control-plane volume, so it survives a restart with the same default persistence. Session records and the artifact index use `sessions.records.path` (default `/var/lib/mayfly/sessions.db`) on the same volume: after a restart, `GET /api/v1/sessions` still lists finished sessions and `GET /api/v1/sessions/{id}/artifact` still downloads their bundles. Disabling `persistence` loses the journal and the session records on every control-plane restart. A bundle that an older build uploaded has no index entry: the object store still holds it, but the API cannot serve it until a session uploads again. A runtime that is mid-turn still finishes its turn, but the thread history from before the restart is gone, and the session's new messages are numbered from the restart time in microseconds so none reuses the in-flight turn's key. The kustomize base (`deploy/k8s/base`) mounts the same state directory from the `mayfly-state` claim.

## Shutdown

A SIGTERM starts one stop sequence with a single budget, `server.shutdown_budget` (default `25s`). The budget splits into the HTTP listener drain, the queue worker drain, and the session manager shutdown, at 20, 40, and 40 percent in that order. Each stage gets its own deadline inside the budget, so a slow drain cannot leave the session manager with an expired context.

A SIGTERM does not remove the pod from Endpoints at the same instant. kube-proxy and the endpoints controller need a moment to drop the pod, so a process that closes its listener immediately can refuse a connection that the Service still routes to it. Both install paths can add a preStop hook that sleeps 5 seconds before Kubernetes sends SIGTERM. The Helm chart renders the hook from `shutdown.preStopSleepSeconds` (default `5`). The kustomize path ships the hook as the optional `deploy/k8s/components/prestop` component.

The hook uses the native Kubernetes `Sleep` action, not an exec command. The `mayflyd` image is distroless and has no shell or `sleep` binary, so an exec hook would fail at termination time. The chart still supports Kubernetes 1.27+. The hook is rendered only on Kubernetes 1.30 or later, where the `Sleep` action is enabled by default. On 1.27-1.29 the hook is omitted and endpoint drain relies on the grace period. Set `shutdown.preStopSleepSeconds` to `0` to disable the hook on every version; the chart then renders no lifecycle block. The kustomize component is also for Kubernetes 1.30 or later only. A 1.27-1.29 API server rejects it, because the `Sleep` action is alpha and off by default there. Leave the component out on those versions and rely on the grace period.

The pod gets `terminationGracePeriodSeconds` before SIGKILL. The chart templates that value from `shutdown.gracePeriodSeconds` (default `35`) and writes `shutdown.budgetSeconds` (default `25`) into `server.shutdown_budget`. The kustomize base sets the same values directly: `terminationGracePeriodSeconds: 35` in `deployment.yaml` and `server.shutdown_budget: 25s` in `configmap.yaml`. The preStop sleep and the stop budget share the grace period, so `helm template` fails when `budgetSeconds` plus `preStopSleepSeconds` is not smaller than `gracePeriodSeconds`. The kustomize manifests cannot fail the way Helm does, so `test/k8s/shutdown_test.go` checks the same sum on the built manifests. The defaults leave 5 seconds for the process to exit after its own budget ends.

With your own manifest, set all three values. A budget plus sleep that reaches the grace period loses the last stage to SIGKILL.

## Operating notes

- Run one control-plane replica. Finished session records and the artifact index survive a restart through `sessions.records`; thread history and the token index do not. Pod adoption after a restart works from ConfigMap and Secret, and the last journaled turn is replayed into the new thread. A session that adoption did not rebuild is recorded as failed, because no runtime can continue its turn. Finalized sessions leave the list after `sessions.retention`; artifact metadata stays until `artifacts.index_retention` passes. Accepted webhook work and the in-flight turn's step journal survive with `bbolt` or `redis` (queue) and `journal.backend: bbolt`.
- Remote skill archives require outbound network access from the control plane at startup. If you prefer GitOps, sync the skill repository to a volume and use `skills.dirs` instead; the platform then needs no fetch capability.

For multiple model providers, deploy LiteLLM and point `llm.base_url` at its Service. A starting manifest is in [examples/litellm/deployment.yaml](../examples/litellm/deployment.yaml); see [providers.md](providers.md) for keys, IRSA, and model aliases.

The control plane needs RBAC for pods, pod logs, secrets, configmaps, networkpolicies, deployments, and services in the session namespace. Service plugins need the same permissions on secrets, services, deployments, and networkpolicies in `plugins.namespace`. See [rbac.yaml](../deploy/k8s/base/rbac.yaml).
- Session pods use a dedicated ServiceAccount with no bindings and token automount disabled.
- Set `runtime.network_policy: true` and verify your CNI enforces NetworkPolicy.
- Add ResourceQuota and LimitRange to cap concurrent sessions.
- Each session creates one Secret, ConfigMap, NetworkPolicy, Pod, and, with `sessions.persistent_workspace`, a workspace PersistentVolumeClaim. Cleanup happens on finalize. If the control plane dies mid-close, the pod remains until its `activeDeadlineSeconds` backstop.
- Local artifacts on an EmptyDir volume are lost when the control-plane pod restarts. Use S3 for durability.
- Artifact bundles can contain sensitive data. Apply bucket encryption, retention, and access policy.
- The web UI exchanges the token for an in-memory session cookie; the token is not stored in the browser. A control-plane restart signs every browser out.
- `kubectl delete namespace mayfly` removes all sessions and control-plane state. Artifacts in S3 remain.

## Troubleshooting

```bash
kubectl -n mayfly logs deploy/mayflyd --tail=100
kubectl -n mayfly get pods -l mayfly.io/managed=true
kubectl -n mayfly describe pod mayfly-<id>
kubectl -n mayfly logs mayfly-<id> -c agent
kubectl -n mayfly get networkpolicy mayfly-<id> -o yaml
```

Common causes:

| Symptom | Check |
|---|---|
| Pod stays Pending | Image loaded or pullable; namespace quota; service account exists |
| Runtime cannot reach control plane | `server.internal_url`, Service name/port, NetworkPolicy egress labels |
| Model calls fail | `llm.base_url`, API key, model allowlist, egress from control plane |
| MCP tool missing | Server assigned to session, upstream reachable from control plane, headers resolved, `tools` allowlist |
| Plugin tool missing | Plugin in the agent `plugins` list, manifest under `plugins/`, `mayflyd -check` output, image allowlist |
| Plugin unavailable at session start | Init and sidecar logs, service Deployment and probes, gateway Secret in `plugins.namespace`, `mayflyd` reconcile errors |
| Service plugin tool fails | Service pod logs, NetworkPolicy egress to `service.egress` and DNS, call token key in `mayfly-gateway-<name>` |
| Ingress cannot reach the API after enabling `networkPolicy.controlPlane` | `networkPolicy.controlPlane.ingressController` selectors match the controller pods; the CNI enforces NetworkPolicy |
| No artifact | Runtime logs; close grace; fallback bundle; store credentials |
| Attach fails | `server.public_url` scheme and host; ticket expiry; ingress WebSocket support |
