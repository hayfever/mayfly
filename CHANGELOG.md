# Changelog

All notable changes are recorded here. The project follows semantic versioning once it reaches 1.0.0. Before that, minor versions may contain breaking changes; patch versions should not.

## [Unreleased]

## [1.0.0-rc.9] - 2026-12-20

### Changed

- Go module dependencies are updated: miniredis v2.41.0, aws-sdk-go-v2 v1.51.0, go-redis v9.24.1, and smithy-go v1.31.1. `mayfly-agent` uses the `node:26-bookworm-slim` base digest `4a58077`.

### Fixed

- `mayfly-agent` rebuilds with Debian security fixes for libexpat (CVE-2026-113351, CVE-2026-115506, CVE-2026-117610, CVE-2026-118370, and CVE-2026-137992; 2.5.0-1+deb12u6) that flagged the published 1.0.0-rc.8 image scan.
- The one-shot runtime test waits for the runtime to return before cleanup, which removes a polling race.

## [1.0.0-rc.8] - 2026-12-15

### Added

- Sessions can be one-shot. `oneShot` on an agent, `one_shot` on a trigger, `one_shot` in a create request, a `generic` webhook payload, or a queue job closes the session once its first turn finishes instead of waiting for `sessions.idle_timeout` or the TTL. An explicit request value wins over the agent, and the default is `false`. `mayfly run --one-shot` sets it, and `GET /api/v1/sessions` reports it as `one_shot`. The flag is preserved in `session.json`, so a replacement pod resumes a journaled turn and then closes.
- Sidecar and service plugins accept `tmpLimit` and `shmLimit`. `tmpLimit` sizes the container's memory-backed `/tmp` and defaults to `64Mi`, which keeps the rendered pod unchanged. `shmLimit` adds a memory-backed `/dev/shm` of that size, for a workload such as a headless browser; unset mounts none. A sidecar gets its own `plugin-shm-<name>` volume, so one plugin cannot reach another's shared memory. A zero, negative, or unparseable size fails validation, and either field changes the rendered spec hash so `Reconcile` rolls the Deployment.
- Egress rules accept an optional `except` list. `runtime.egress[].except` and `service.egress[].except` remove narrower subnets from a rule's `cidr`, rendered as a NetworkPolicy `IPBlock`. This allows a broad CIDR such as `0.0.0.0/0` on port 443 while it excludes private, loopback, link-local, and cloud metadata ranges. Each entry must parse, use the same IP family, and be strictly narrower than and inside `cidr`; validation lives in `internal/egress` so `config` and `plugin` share one rule and neither imports Kubernetes. An unset list renders no `except` field, so existing policies are unchanged. `plugin.Manifest.SpecHash` includes the list, so a changed `except` rolls the service objects.

### Fixed

- `mayfly-agent` bumps its `node:26-bookworm-slim` base digest (`c54438b`) and rebuilds with Debian security fixes for util-linux (CVE-2026-53613, 2.38.1-5+deb12u4) and glibc (CVE-2026-136270, 2.36-9+deb12u15) that flagged the published 1.0.0-rc.7 image scan.

## [1.0.0-rc.7] - 2026-12-07

### Added

- The chart can render an opt-in control-plane NetworkPolicy. `networkPolicy.controlPlane.enabled` (default `false`) adds one Ingress-only policy for `mayflyd`: the API port admits session pods in `config.sessions.namespace`, the ingress controller, and `apiPeers`; the separate metrics port admits only `metricsPeers`. It renders no egress rules and does not change the per-session policy. The chart fails the render when the values would close traffic silently, and `test/chart/networkpolicy_test.go` asserts both the enabled and the default-off renders (#73).

### Changed

- The 1.0 cleanup removes unexported helper leftovers that had no production caller: `emitter.EmitStep`, `agent.Version`, `runner.WaitDone`, `mcp.NewHTTP`, `config.ScopeNames`, `skills.LoadDirs`, and `Manager.pendingAdoption`. `pluginhost.Host.Tools` is gone because `Tool` covers the read. `k8s.NewForClient` stays exported and is now the one constructor `NewClient` uses (#102).

## [1.0.0-rc.6] - 2026-12-05

### Added

- The web UI gains an Artifacts tab beside Thread and Transcript. It lists the workspace files a finished session stored in its bundle and previews one as text. The preview is bounded at 2 MiB and reports a binary or truncated file instead of decoding it, with a pointer to the bundle download. Two read routes back it: `GET /api/v1/sessions/{id}/artifact/files` and `GET /api/v1/sessions/{id}/artifact/file?path=`. Both take `sessions:read`, read the stored bundle before the session record, and answer `404` for a missing file, artifact, or session.
- `POST /v1/responses` serves the OpenAI Responses API a harness such as Codex speaks, and `cmd/mayfly-harness-codex` is a working adapter with a Dockerfile. `cmd/mayfly-harness-pi` and its Dockerfile ship the Pi adapter. Claude Code, Codex, and Pi now all have working adapters and Dockerfiles under `examples/`.
- `POST /v1/messages` serves the Anthropic Messages API a third-party harness such as Claude Code speaks. The control plane translates the request to the one OpenAI-compatible upstream and the answer back, including streamed server-sent events. The session token authenticates it, the session's model overrides any model the harness names, and the call is admitted and charged against the same per-session budget as the built-in loop. A base64 image is translated; a URL image source is dropped rather than fetched. `internal/harnesskit` holds the bundle export and finalize an alternate harness needs, and `cmd/mayfly-harness-claude` is a working Claude Code adapter.
- `test/ci` parses every workflow and fails when an e2e job or the `make e2e` step loses its timeout, when the job timeout is not greater than the step timeout, or when the diagnostics collect and upload steps are not cancel-safe. The `e2e-policy` job in verify.yml runs the check with the import retry fixtures (#112).
- Generic and Datadog triggers accept an optional `timestamp_window` (for example `5m`). With it set, a request must carry `X-Mayfly-Timestamp` in Unix seconds inside the window, and the HMAC signature covers `<timestamp>.<body>`, so a captured body cannot be replayed under a fresh timestamp header. A missing, malformed, or stale timestamp is `401`; a body-only signature and the static `X-Mayfly-Token` are refused while the window is on because both are replayable. The key is omitted by default, and then verification is unchanged. A negative window, the key on a `github` or `slack` trigger, or the key with `allow_unsigned` fails startup. `FuzzGenericDatadogTimestampHMAC` covers both windows, and the `fuzz-triggers` job runs it on pull requests (#101).

### Changed

- The e2e `make e2e` step has a 35-minute timeout in e2e.yml and e2e-stability.yml, and the upgrade `make e2e-up` and `make e2e-test` steps have 15 minutes. The 45-minute job timeout stays, so the diagnostics collect and upload run with `if: always()` after a step timeout or a cancellation instead of leaving no artifact (#112).

### Fixed

- The `mayfly-agent` image ships node-tar 8.1.3 instead of 7.5.22, so the image scan reports no fixed HIGH or CRITICAL vulnerability for it. npm 12.2.3 has no release on tar 8, so the image applies the npm, pacote, and node-gyp tar 8 source changes from `hack/patches/npm-12.2.3-tar-8.patch`.
- `k3d_import_images` waits for a node that cannot answer `crictl`, for example a node whose container is restarting, and retries the import instead of returning at once. The three-attempt bound is unchanged; a persistent failure still prints the missing image and node and exits nonzero (#112).

## [1.0.0-rc.5] - 2026-11-29

### Added

- The control-plane Deployment renders a `lifecycle.preStop` hook with the native Kubernetes `Sleep` action, so Endpoints and kube-proxy drop the pod before `server.Shutdown` closes the listener. `shutdown.preStopSleepSeconds` (default `5`) sets the duration, and `0` omits the hook. The hook is rendered only on Kubernetes 1.30 or later; the chart floor stays 1.27+, and on 1.27-1.29 the hook is skipped so endpoint drain relies on the grace period. `test/chart/shutdown_test.go` asserts the hook, the version gate, and the shutdown invariant, and the `chart` job in verify.yml runs it (#98).
- The kustomize manifests gain an opt-in `deploy/k8s/components/prestop` component that adds a 5 second native `preStop` `Sleep` hook to the control-plane pod. The component is for Kubernetes 1.30 or later only. `test/k8s/shutdown_test.go` builds the manifests with `kubectl kustomize` and asserts the hook, the grace period, the budget, and the drain invariant, and the `chart` job in verify.yml runs it (#98).

### Changed

- The chart default `shutdown.gracePeriodSeconds` is `35`, so `shutdown.budgetSeconds` plus `shutdown.preStopSleepSeconds` fits inside the grace period with a 5-second exit margin. `helm template` now fails when the sum is not smaller than the grace period, with a message that names all three values (#98).
- `deploy/k8s/base` now sets `terminationGracePeriodSeconds: 35` and `server.shutdown_budget: 25s`, matching the chart defaults. The local overlay keeps the `25s` budget in its replaced config. The base manifest has no preStop hook, so it stays valid on Kubernetes 1.27+. A budget plus sleep that reaches the grace period still loses the last stage to SIGKILL.

### Deprecated

- `server.token_env` is deprecated in favor of `server.tokens`, which names each token with its scopes, `secret_env`, and optional `expires_at`. The key still works for the rest of 1.x: when `server.tokens` is empty it supplies one admin token named `default`, and the control plane logs one warning at startup while it supplies the token. Removal waits for 2.0.0 at the earliest (#99).

### Fixed

- `recoverPanics` re-panics `http.ErrAbortHandler` and writes no error body once a handler has committed a response, including a 101 Switching Protocols status written without a hijack. A deliberate abort or a mid-stream panic no longer appends a 500 to a partial body, while a panic before any write still returns the existing JSON or plain `/internal/` 500. The panic log records `headers_sent` (#103).
- Broker log lines redact userinfo, query, and fragment from configured URLs. An invalid `llm.base_url` is logged by scheme, host, and path, and a transport error is logged with its request URL redacted, so a credential in `llm.base_url` or an MCP server URL no longer reaches stderr. Client responses stay generic (#104).
- The release `publish` job checks out the repository so it can run `hack/publish-release.sh`, and sets `GH_REPO` so `gh` names the repository without relying on the working tree. It checks the latest marker with `GET /repos/{owner}/{repo}/releases/latest` instead of the invalid `gh release view --json isLatest`, which failed the 1.0.0-rc.4 release run.

## [1.0.0-rc.4] - 2026-11-27

### Added

- `hack/image-scan.sh` is the single image scan policy, with trivy pinned in `.github/trivy-version`. It scans `linux/amd64` and `linux/arm64` for fixed HIGH or CRITICAL vulnerabilities, fails when either platform fails or trivy itself errors, and prints the image and platform. It runs in ci on image-affecting changes, nightly from `main`, as the `preflight-scan` job of the stability gate, and as the release scan before signing. `test/imagepolicy` checks that every workflow routes through the script and keeps the policy, and `hack/test-image-scan.sh` checks the script's exit codes with a fake trivy.

### Fixed

- The `mayfly-agent` image upgrades its Debian packages when it builds, so security fixes released after the pinned `node:26-bookworm-slim` digest are installed. The rc.3 image failed the release scan on CVE-2025-6020 in `libpam0g`, `libpam-modules`, `libpam-modules-bin`, and `libpam-runtime` (1.5.2-6+deb12u2, fixed in 1.5.2-6+deb12u3).

## [1.0.0-rc.3] - 2026-11-27

This candidate was tagged but not published: the release scan failed on the agent image (CVE-2025-6020 in libpam), so only the mayflyd image exists. Use 1.0.0-rc.4.

### Added

- `hack/e2e.sh` and `hack/k3d-up.sh` import images through `hack/lib/k3d-images.sh`, which checks every image on every k3d server and agent node after the import, retries the missing images three times with backoff, and fails with `image X missing on node Y` plus a per-node image list. `hack/test-k3d-images.sh` checks the name matcher with fixture JSON (#52).
- A per-session model budget. `sessions.max_llm_tokens` and `sessions.max_llm_requests` (both default `0`, which is off) cap forwarded model calls, and an agent manifest can override either value. The session object reports `llm_usage` and `llm_budget`, and the control plane exports `mayfly_llm_tokens_total` and `mayfly_llm_usage_estimated_total`. A call at the limit gets `429` with code `llm_budget_exhausted`, an overlapping call gets `429` with code `llm_busy` and `Retry-After`, and an exhausted budget appends an `error` event and closes the session with reason `llm_budget_exhausted` (#49).
- A TLA+ model of the session lifecycle and resume protocol in `spec/tla`, checked by `hack/tlc.sh` and the `tlc` job in `.github/workflows/verify.yml`. See [docs/formal-verification.md](docs/formal-verification.md).
- Native Go fuzz targets for webhook verification and parsing, persisted queue jobs, journal steps, session records, runtime events, HTTP request bodies, the hub, and bundles. `hack/fuzz.sh` runs every target, and the `fuzz-nightly` job runs them on a schedule.
- `sessions.max_event_bytes` (default 64 KiB) caps one runtime event (#44).
- `sessions.event_buffer_bytes` (default 8 MiB) bounds the retained thread bytes per session in addition to `sessions.event_buffer`. The default is sized so `max_concurrent` sessions do not exceed a small control-plane memory limit (#44).
- `sessions.inbox_buffer_bytes` (default `sessions.event_buffer_bytes`, 8 MiB) bounds the human messages the runtime has not read, in addition to `sessions.event_buffer`. The oldest message is dropped first, and a runtime event still never evicts an unconsumed message. Worst case per session falls from about 164 MiB to about 16 MiB at the defaults (#44).
- `server.body_read_timeout` (default `30s`) bounds a request-body read on `/api/v1`, `/hooks/{name}`, and the internal JSON endpoints. A stalled body gets `408 request_timeout` and the connection closes (#48).
- The Helm chart and `deploy/k8s/base` expose `sessions.event_buffer_bytes`, `sessions.inbox_buffer_bytes`, and `sessions.max_event_bytes` (#44).
- `spec/tla/BodyReadDeadline.tla` checks that a stalled request body cannot keep a handler waiting past the read deadline (#48).
- `spec/tla/HubRetention.tla` checks the per-event cap, the thread and inbox byte budgets, the contiguous retained suffix, the inbox exemption and byte and count caps, and the dedup-key table. `hack/tlc.sh` runs a cfg's module by its basename prefix, and five `_buggy.cfg` files prove the invariants bite (#44).
- A schedule accepts an optional `timezone` field with an IANA name such as `America/Chicago`, and the cron fields are read in that zone. Omitted or empty means `Etc/UTC`, so existing bundles keep their UTC slots. Daylight saving follows Vixie cron: a selected time in the spring-forward gap fires once at the transition instant, and a selected time in the fall-back overlap fires once at the first occurrence. Expressions whose hour field selects every hour run on real elapsed time. `GET /api/v1/schedules` reports the zone, and the IANA database is compiled into `mayflyd` (#68).
- `spec/tla/CronTimezone.tla` checks the spring-forward transition fire and the single fall-back fire, with `_buggy.cfg` files that must fail on `GapFiresAtTransition` and `FallbackFiresOnce` (#68).

- `FuzzToolResultContent` checks the MCP image parser bounds, MIME allowlist, and byte-free text rendering (#71).
- MCP tool results keep `image` content blocks and pass them to the model as provider content parts, for a model that accepts them. Text and image parts travel through the tool gateway ledger, the runtime conversation, and the artifact bundle. `mcp.max_image_bytes` (5 MiB), `mcp.max_result_image_bytes` (5 MiB), and `mcp.max_session_image_bytes` (8 MiB) bound the content, and only PNG, JPEG, GIF, and WebP are accepted. An invalid or oversized image becomes a visible error result instead of an omit placeholder. `llm.tool_result_images` (default true) declares provider support; when false, each image becomes a labeled placeholder and the `tool_result` event reports `images_omitted`. Audit records and traces never contain image bytes. Audio has no supported tool-result content part and remains a labeled placeholder (#71).
- `spec/tla/ReleaseGating.tla` checks that nothing publishes without the release gate, that a public release has its signed checksums, image, and chart, that an image tag never names an unsigned digest, and that a release candidate never takes the `latest` marker. `hack/release-gate` and `internal/releasegate` decide the gate from workflow-run payloads, with unit tests and `FuzzDecide` (#50).

### Changed

- Every third-party GitHub Action in `.github/workflows` is pinned to a full commit SHA with the release tag in a trailing comment, and the root `Dockerfile` base images are pinned to their multi-arch index digests. Dependabot keeps the pins current (#51).
- A successful health probe or metrics scrape (`GET /healthz`, `GET /readyz`, `GET /metrics`) logs at debug level instead of info. A failed probe or scrape, and every other request, stays at info (#51).
- The release workflow gates every `v*` tag, including release candidates, on a green `ci` run and a successful 20-run `e2e-stability` run for the tagged commit. A failed gate fails before anything is built or published, and a successful rerun attempt counts for both workflows. A stability dispatch counts by `head_sha` or by an exact `sha=<40-hex>` run-name, so a run dispatched on `main` covers the commit it names. An annotated tag is peeled to its commit before the lookup (#50).
- The GitHub release is created as a draft and stays a draft until the images, chart, and signatures exist; a final `publish` job makes it public with an explicit `latest` value. A final release is latest and an RC is not, decided by a goreleaser `make_latest` template and by the same check in `publish`. Image digests are signed before their tags are created, and `checksums.txt` carries a keyless cosign bundle that `cosign verify-blob` checks (#50).

### Fixed

- A webhook delivery key (`X-GitHub-Delivery`, Slack `trigger_id`, or `Idempotency-Key`) that is not valid UTF-8 is rejected with `400` instead of sanitized to U+FFFD. Sanitizing mapped two different deliveries to one dedupe key, so the second was dropped as a duplicate. Accepted keys stay valid UTF-8 and are used verbatim, and `FuzzParseUntrusted` keeps the failing input as a seed (#61 follow-up, scheduled verify run 45635308722).
- A model call that reports no usage is billed its request bytes over four plus its response bytes over four, and the completion part stops at the call's `max_tokens`. One estimated call therefore never charges more than the reservation the admit hook recorded (#49).
- A model call that panics after it was admitted is counted in `mayfly_llm_requests_total` and `mayfly_llm_request_duration_seconds`, and a reservation the record store cannot keep is labeled `persist_failed` in `mayfly_llm_requests_total` instead of `error` (#49).
- A Streamable HTTP MCP server that answers with `text/event-stream` can deliver a legal image tool result: the SSE decoder, the HTTP JSON body, and the stdio line share an 8 MiB response bound instead of a 4 MiB SSE line bound (#71).
- An image tool result whose encoded base64 length cannot fit the configured limits is rejected before the base64 decode, so an oversized payload never allocates its decoded buffer and the caller still gets the existing rejected-image text part (#71).
- A client that sends headers and then stalls the request body no longer pins a handler goroutine and connection. The handler sets a read deadline, answers `408 request_timeout`, and closes the connection. This covers `/api/v1` JSON bodies, `/hooks/{name}`, and the internal JSON endpoints; WebSocket attach, streams, the LLM proxy, and artifact uploads keep their own behavior (#48).
- The inbox of unread human messages is bounded by bytes as well as entries, so an authenticated sender cannot queue about 164 MiB per session. A later human post drops the oldest message, and a runtime event still cannot evict an unconsumed one (#44).
- Audit lines no longer depend on `MAYFLY_LOG_LEVEL`. A dedicated always-enabled logger writes them to stderr, so `warn` or `error` quiets the request log without dropping the audit trail. An unknown `MAYFLY_LOG_LEVEL` now logs one warning and keeps the info fallback (#46).
- A failed bearer or web-session authentication on a scoped `/api/v1` route writes one audit line with `token_name` `unknown` and increments `mayfly_auth_failures_total{via}`. Failed authentication is limited per client at 10 per minute with a burst of 20 and returns `429` with `Retry-After`; a successful credential is never limited. `server.trust_forwarded_for` opts in to `X-Forwarded-For` as the limiter key behind a trusted proxy. A resolved token secret shorter than 32 characters is rejected at load (#47).
- A panic in a queue job handler or in background session work no longer ends `mayflyd`. The queue worker recovers, logs the panic with a stack trace, Nacks the job, and buries it after `queue.max_attempts`. Background session work logs the panic and still releases shutdown. The WebSocket reader recovers and logs with the session id, and a source fan-out projection reports an item error. `Claim` now counts the in-flight attempt, so a job whose worker crashes is also buried after the limit instead of crashing in a loop. Adds `mayfly_panics_total{component}` (#45).
- A human message and a session's initial prompt are written to a durable pending-inbox record before the `202` or the create response, and adoption redelivers them under their reserved turn keys after a control-plane restart. Previously a restart before the runtime started the turn lost both, even though the sender had been acknowledged. The runtime now applies backpressure instead of dropping a message when its queue is full (#59).
- The Helm chart renders the session Role and RoleBinding in `config.sessions.namespace` and binds the control-plane ServiceAccount to them. A separate sessions namespace now works; previously every session create failed with 403. The plugin Role is rendered only when `config.plugins.namespace` differs from the sessions namespace (#43).
- Retrying a buried queue job whose trigger has no name no longer rewrites its stored payload with a derived name.
- A pre-0.2 legacy queue job missing fields the envelope reader requires is rejected when read, instead of being rewritten on retry into a payload that can never be claimed.
- An artifact bundle entry whose name is not valid UTF-8 is written with the same name the manifest lists.
- A runtime event's text and payload strings are truncated rune-safely at `sessions.max_event_bytes` instead of being retained whole (#44).
- A session title derived from a webhook field or sent to the API is capped at 200 bytes, rune-safely, before it reaches the queue envelope or the session record (#44).
- A webhook header or prompt with invalid UTF-8 can no longer produce an invalid session title: invalid bytes are stored as U+FFFD (#44).
- The hub evicts the oldest thread events when a session exceeds `sessions.event_buffer_bytes`, and keeps an unconsumed human message in the inbox through a runtime event flood (#44).
- A journaled event restored at adoption is truncated to `sessions.max_event_bytes`, so a journal entry larger than the cap cannot retain an oversized event (#44).
- The control plane passes `sessions.event_buffer_bytes` to the hub, so the setting takes effect instead of leaving the hub on its default (#44).
- The e2e `TestSessionLLMBusyDoesNotCharge` no longer assumes a model call is settled when the agent's reply is visible. It probes the proxy until the earlier call releases the session's in-flight slot, retries the slow call while it is refused `llm_busy`, and asserts the ledger from that settled baseline. `spec/tla/TokenBudget.tla` separates `Observe` (the client has `data: [DONE]`) from `Charge` (the slot is released), checks `ObserveKeepsSlot` and `NoBusyAfterSettled`, proves `BusyRetryAdmitted`, and `TokenBudget_observe_implies_settled_buggy.cfg` must fail on `NoBusyAfterSettled`; `TestInternalLLMBusyUntilUpstreamEOF` and `FuzzServeLLMBudget` cover the same window. `hack/e2e.sh` streams each control-plane pod's log into `$E2E_ARTIFACTS/pods`, so a pod that a restart or upgrade test deletes still leaves its log (#49 follow-up).
- The e2e `TestSessionLLMBusyDoesNotCharge` no longer fails when the `kubectl port-forward` tunnel drops a call before the control plane admits it. `tunnelRetryAfter` repeats a probe or the slow call only after a transport error while the session's admitted request count did not move, and a dropped call that moved the count fails as a lost response instead of repeating a billed call. `TestTunnelRetryAfter` and `FuzzTunnelRetryDecision` cover the decision without a cluster, and `hack/e2e.sh` passes `E2E_ARTIFACTS` to the suite, which copies each `kubectl port-forward` stderr to `$E2E_ARTIFACTS/port-forward-<n>.log`.
- The e2e `TestDeadLetter` no longer fails on a claim that a rolled-back session start deleted but Kubernetes still lists. The check reads each session object's `deletionTimestamp`: an object without one fails at once as a real leak, and the test then waits up to 30 seconds for a terminating object to disappear. `parseLeftovers` and `unterminatedLeftovers` (`e2e/leftovers.go`) hold the decision, with `TestParseLeftovers`, `TestUnterminatedLeftovers`, and `FuzzLeftoverParse` covering it without a cluster. `CreateSession`'s rollback now logs every delete error that is not `NotFound` with the session ID and `kind/name`, and still runs the remaining deletes.

## [1.0.0-rc.2] - 2026-11-20

No code, API, configuration, or persisted-format changes since 1.0.0-rc.1.

### Changed

- The README describes the current release: a new banner, a grouped feature list, current known limitations, and a diagram that shows the direct queue interface. The non-goals and project layout moved to [docs/architecture.md](docs/architecture.md).
- [docs/architecture.md](docs/architecture.md) describes the 1.0 system: the credential broker, gateway rate limits and audit, queue producers and the admin API, schedules and sources, skills, web UI authentication, storage and runtime backends, and metrics.
- Every Markdown file was checked against the code and corrected where it had drifted, including the `sources.concurrency` default, the trigger burst default, the supported versions in [SECURITY.md](SECURITY.md), and the deprecated `MAYFLY_TOKEN` in [docs/deprecation.md](docs/deprecation.md).
- The Helm chart and `api/openapi.yaml` report version `1.0.0-rc.2`.

## [1.0.0-rc.1] - 2026-11-20

### Added

- `skills.cache_dir` stores verified skill source archives by SHA-256, so a control-plane restart does not need the archive host. An empty value derives `<journal directory>/skill-cache`. Unreferenced entries are pruned at startup.
- `docs/api-reference.md`, generated from `api/openapi.yaml` by `go run ./hack/apidoc`. The `-check` flag exits 1 with a diff when the committed file is stale.
- Drift tests that compare the `bearerAuth` scope of every route with the spec, the scope table in [docs/security.md](docs/security.md) with the route table, and the error codes in `internal/httpapi/errors.go` with the spec and [docs/api.md](docs/api.md).
- `POST /api/v1/auth/session` exchanges an API token for an `HttpOnly`, `SameSite=Strict` session cookie plus a CSRF cookie. `GET` reads the session and `DELETE` signs out. A mutating cookie request must send `X-Mayfly-CSRF`, and an `Origin` header must match the deployment.
- The web UI restores its session from the cookie on load and has a Sign out control.
- Stability gate for 1.0. `.github/workflows/e2e-stability.yml` runs the e2e suite 20 times, splitting the runs across the bbolt and redis queues, plus `hack/stress.sh 20`; the `gate` job fails unless every run passes and writes one pass or fail row per run to the run summary. Trigger it with `gh workflow run e2e-stability.yml -f runs=20 -f ref=main` before a release tag. Run the repeated unit tests locally with `hack/stress.sh` or `make stress`.
- [docs/migrating-to-1.0.md](docs/migrating-to-1.0.md) lists the operator changes from 0.3.0 to 1.0.0-rc.1.

### Security

- Metrics labels no longer take values chosen by a client or a model. `mayfly_http_requests_total` and `mayfly_http_request_duration_seconds` record a non-standard HTTP method as `OTHER`, so unauthenticated requests with arbitrary methods cannot create unbounded series. `mayfly_gateway_calls_total` labels a denied call to a tool the session does not have as `tool="unknown"`.
- Release binaries and images build with Go 1.27.4 or later (GO-2026-6859, an HTTP/1 server crash in `net/http`). The release workflow fails on an older toolchain.
- The web UI no longer stores the API token in browser localStorage. It keeps the token in the form field only long enough to exchange it, then clears the field. An old `mayfly.token` value is removed from storage on load.

### Fixed

- A plugin call no longer waits out its full tool timeout when the plugin answers and exits. The stdio client closed the response stream only when its reader reached end of file, so a server that exited right after its answer could lose that answer and leave the call blocked. The stream now closes on every exit path.

### Changed

- The Helm chart and `api/openapi.yaml` report version `1.0.0-rc.1`.
- golangci-lint runs in CI (`.golangci.yml`).

## [0.3.0] - 2026-11-19

### Added

- `mayfly help` lists every command and every flag.
- `mayfly artifact --output FILE` as the long form of `-o`.
- `--json` on `mayfly get`, `mayfly send`, and `mayfly version`. Every command that prints data now accepts it.
- Configurable webhook body limit. `server.webhook_max_body_bytes` sets the default at 1 MiB, and `triggers[].max_body_bytes` overrides it for one trigger. A body over the limit returns `413 payload_too_large` before signature verification, so it spends no rate-limit token. The chart exposes both keys under `config`.
- Persisted-format compatibility fixtures under `test/compat`. One set holds the 0.2.0 layout of the queue (bbolt and redis), journal, schedule watermark, and session records, and tests open every set with the current build. `go run ./test/compat/gen` writes the set for a release, and [docs/development.md](docs/development.md#persisted-formats-and-migrations) describes how a layout change adds a migration case.
- `hack/surface-diff.sh` fails CI when the `mayfly` CLI surface changes without a recorded break. The surface is generated into `cmd/mayfly/testdata/cli-surface.txt` from the flag sets the commands parse, and `go test ./cmd/mayfly -run TestCLISurface -update` records a change.

### Breaking changes

- `mayfly get` printed JSON with no flag. It now prints a readable summary by default; add `--json` to get the API object.
- `--json` output for a session no longer includes a `backend` field. The CLI decoded the API response into a local struct and wrote it back; it now writes the API object unchanged.

### Fixed

- The load harness deletes a webhook job's session when the job creates it after the harness stops waiting for that job. The final report counts the sessions it cleans up and the ones it leaves behind.

### Changed

- `--json` output for `run`, `ls`, `agents`, and `events` is the API object unchanged. Fields the CLI does not model pass through, and the CLI no longer adds or drops fields.
- `Trigger.kind` and the `kind` field of a `user_message` event are documented as open strings. Clients must ignore a value this build does not know.
- Install and release docs describe the public 0.2.0 images and chart, verify releases by digest with cosign, and [docs/security.md](docs/security.md) adds an attacker-by-asset threat model.

## [0.2.0] - 2026-11-19

Operators moving from 0.1.x or a release candidate should read
[docs/migrating-to-0.2.md](docs/migrating-to-0.2.md).

### Added

- Durable session records and artifact index in `sessions.db`, with a stored `format_version`. A restarted control plane lists finished sessions that retention still covers, and artifact downloads keep working across a restart.
- Bounded adopt retries. A failed adopt backs off from 15s to 2m and stops after 10 attempts instead of retrying every session.
- Shutdown budget (`shutdown.budgetSeconds`, `server.shutdown_budget`) for the HTTP drain, queue worker drain, and session manager shutdown.
- API error envelope `{"error":{"code","message","details?"}}`, cursor pagination with `items` and `next_cursor`, and an OpenAPI 3.1 spec at `api/openapi.yaml`.
- `hack/api-diff.sh`, which fails CI on a breaking API change. It accepts additive optional fields in `api/job.v1.schema.json` and rejects removals, renames, retypes, and required-field changes.
- Versioned queue job envelope `api/job.v1.schema.json`, documented in [docs/queue-jobs.md](docs/queue-jobs.md). Producers and stores encode and decode it through one codec, and the job id is derived from the idempotency key.
- Typed event payloads in `internal/model`, with a schema per type in the OpenAPI document and the contract in [docs/events.md](docs/events.md).
- Named API tokens with scopes under `server.tokens`, plus one audit line per authenticated, mutating `/api/v1` request.
- Prometheus metrics and one structured request log line per request with a request id. `GET /metrics` requires a token with the `admin` scope on the main port, or is served on a separate address.
- Release supply chain: Trivy scans both image architectures before a tag exists, and cosign signs the image digests and the chart with the workflow identity. The Helm chart validates its values with `values.schema.json`.
- Operator runbook with upgrade, state-volume backup and restore, dead-letter triage, stuck-session recovery, and restart steps. Deprecation policy in [docs/deprecation.md](docs/deprecation.md).
- An end-to-end upgrade test that runs one release against the previous release and checks that in-flight sessions resume.
- A reproducible load and soak harness at `hack/loadtest`, with `make loadtest` and [docs/loadtest.md](docs/loadtest.md). It drives N concurrent sessions and webhook triggers against Mayfly with the `llmstub` backend and reports p50, p95, and p99 latency, error rate, session throughput, and goroutine and memory growth. It runs against local k3d or any kubeconfig and does not create cloud resources or use real model keys.
- `/metrics` also exposes the standard Prometheus Go and process collectors, so a soak can watch runtime growth.
- `POST /api/v1/schedules/{name}/run` returns the full accepted-job object. The webhook, manual schedule run, and dead-job retry use one accepted-job shape.
- Documented the complete set of unauthenticated routes in [docs/api.md](docs/api.md#public).

### Breaking changes

- Every API error now uses the JSON error envelope. A missing or unknown token returns 401 with code `unauthenticated`. An unknown error returns 500 `internal` instead of a 400 body, and an unmatched `/api` path returns the envelope. A create that fails after the session exists returns 500 with `details.session_id`.
- List responses from `GET /api/v1/sessions`, `GET /api/v1/queue/dead`, and `GET /api/v1/schedules` return `items` and an optional `next_cursor` instead of the former `sessions`, `dead`, or `schedules` array. `limit` accepts 1 to 500, and any other value is `400 invalid_request`. Schedules are sorted by name.
- CLI errors print `code: message` instead of a bare message. `MAYFLY_TOKEN` is a deprecated alias for `MAYFLY_API_TOKEN` and prints one warning.
- `mayflyd` exits with code 2 when no API token is configured. It no longer generates a token and writes the secret to the log.
- A non-empty `server.tokens` list replaces `server.token_env`. Every `/api/v1` route requires a scope. The legacy `default` token keeps the `admin` scope, and `POST /api/v1/sessions/{id}/attach-ticket` requires `sessions:write`.
- Third-party producers and consumers of the raw queue payload must use the version 1 envelope. Mayfly still decodes the v0.1.0 and release-candidate shape, and rewrites it on the next record write.
- The Go API changed for importers of the internal packages: `queue.Job.Delivery` is now `queue.Job.IdempotencyKey`, `queue.KindSession` is `"session.create"`, `queue.KindSource` is `"source.run"`, and `model.Event.Data` and `journal.StepEvent.Data` are `model.EventData` instead of `map[string]any`. The HTTP and WebSocket wire format is unchanged.
- A restarted control plane now lists restored finished sessions and returns 204 for `DELETE` on them. A stored state file with a `format_version` newer than the build stops startup. The new `sessions.db` must be on the control-plane PersistentVolume.
- Helm value `replicaCount` is removed, and `values.schema.json` rejects unknown top-level values. The chart pins one replica. `shutdown.budgetSeconds` must be less than `shutdown.gracePeriodSeconds`, or `helm template` fails.
- The default LiteLLM image tag changes from `main-stable` to `v1.110.0`.
- Published images and the chart are signed from 0.2.0. Releases before 0.2.0 have no signature.
- `GET /api/v1/queue/jobs/{id}` returns `409 conflict` with the decoder reason for a job whose stored payload cannot be decoded. It returned `503 unavailable` before. A client that retried on `503` must stop retrying on `409`.
- A version 1 `session.create` without a prompt, or a `source.run` without a complete source, is buried with a reason. It is no longer claimed and retried.
- Two envelopes with the same `idempotency_key` and different ids are duplicates. A producer-supplied id does not change the dedupe key.
- `POST /api/v1/queue/dead/{id}/retry` returns the shared accepted-job object `{"accepted","duplicate","job_id","delivery","status"}`. It returned `202 {"retried":true,"id":"..."}` before.
- Session JSON no longer includes `backend`, `pod_name`, or `artifact.uri`. This covers `POST /api/v1/sessions`, `GET /api/v1/sessions`, `GET /api/v1/sessions/{id}`, and the WebSocket hello. Download the bundle through `GET /api/v1/sessions/{id}/artifact`.
- Unknown fields in `/api/v1` request bodies return `400 invalid_request`. Webhook bodies from external senders stay permissive.
- `Event.type` and `Trigger.kind` are no longer closed enums in the OpenAPI document. A new type or optional field is additive. A rename or removal is breaking.

### Fixed

- [docs/loadtest.md](docs/loadtest.md) no longer presents `e2e/values.yaml` as a load test configuration. It lists the session timeouts that complete stub sessions and the volume attach delay on cloud providers.
- Images are built with `golang.org/x/net` 0.62.0 (CVE-2026-78661) and the agent image ships npm 12.2.3 (undici and brace-expansion CVEs).
- The release workflow signs the Helm chart by digest.
- The plugin shim drops readiness as soon as a child request fails, so `/readyz` no longer passes after the child has exited.
- Adoption reports the current attempt count and the correct singular or plural in the failure message. `DELETE` is safe against an adoption retry in flight.

## [0.1.0] - Not released

0.1.0 shipped only as `v0.1.0-rc.1` and `v0.1.0-rc.2`; 0.2.0 superseded it.

### Added

- Ephemeral agent sessions created by API, generic webhook, GitHub, Slack, or Datadog triggers.
- One hardened Kubernetes pod per session, with a local process backend for development.
- Interactive shared thread over WebSocket, with a web UI and `mayfly attach` CLI.
- MCP servers: stdio inside the session image and HTTP through the control-plane credential proxy.
- Plugins: MCP servers declared in a bundle under `plugins/<name>/plugin.yaml`, in one of three placements. `inline` runs the plugin as a child of the runtime, `sidecar` runs it in the session pod behind a Unix-socket shim, and `service` runs a Deployment that `mayflyd` reconciles and shares across sessions. Tool names are `plugin_<plugin>_<tool>` in every placement.
- A tool gateway in `mayflyd` for every non-built-in tool call. It holds the session's grant, records each call in a durable ledger keyed by `<session>/<turn>/<step>`, attaches the idempotency key, enforces call timeouts, plugin rate limits, and an in-flight cap, signs sidecar and service call tokens, and writes an audit record without arguments or results.
- `cmd/mayfly-plugin-shim`: `install-self` and `copy` stage plugin trees into a pod; `serve` supervises a stdio plugin and serves it over streamable HTTP with token checks and replay dedupe; `probe` backs the startup and readiness probes.
- `mayfly plugin init|check|test` for offline plugin work, with Go, Python, and TypeScript scaffolds, plus the `examples/plugins/notify` (sidecar), `tickets` (service), and `word-count` (inline) plugins.
- Service plugin support in `internal/pluginsvc`: one Deployment, Service, NetworkPolicy, and gateway key Secret per plugin, reconciled at startup and on an interval, with pruning, a `resourceVersion` update on spec change, and an `http` transport for plugins that serve MCP themselves.
- Sidecar support: native sidecar containers on a shared socket volume, one `gateway-key` in the session Secret mounted only into sidecars, and call tokens that the shim verifies.
- `plugins:` configuration block (`namespace`, `reconcile_interval`, `prune`, `audit_path`, `max_inflight_calls`) and `runtime.plugin_volume_limit`.
- `mcp.servers[].tools` to allowlist a server's tools, and `mcp.servers[].idempotent_tools` to mark the tools that are safe to repeat.
- Markdown skills from local directories and SHA-256-pinned remote archives or repository links.
- Selectable agent manifests with prompt templates, model, skills, MCP servers, plugins, limits, and shell policy.
- In-image harness selection through `mayfly-harness`, with a built-in Mayfly fallback.
- Artifact export containing conversation, events, traces, workspace files, and a manifest.
- Local filesystem and S3-compatible artifact stores.
- Scoped per-session tokens. LLM, MCP, and object-store credentials stay in the control plane.
- Pod isolation defaults: non-root, read-only root filesystem, all capabilities dropped, no service-account token, and default-deny ingress with limited egress.
- LiteLLM gateway configuration and deployment examples for OpenAI, Anthropic, Bedrock, OpenRouter, and internal backends.
- Helm chart with optional LiteLLM, ingress, inline skills and agent manifests, image digests, and LiteLLM IRSA support.
- `mayfly transcript <id>` prints the session's agent prompt and model messages, including tool calls and results.
- Versioned CLI, control-plane, and agent builds with commit and date metadata.
- End-to-end suite on k3d (`make e2e`, bbolt and Redis in CI). k3s ships a kube-router controller that enforces NetworkPolicy on flannel, so no second CNI is installed: signed webhooks for every trigger type, dedupe, rate limits, queue durability across a control plane restart, dead letters, enforced network isolation, MCP, WebSocket attach, close, artifacts, TTL expiry, and cleanup. It also runs against an existing cluster.
- CI and release workflows: tests, Helm lint, k3d e2e, multi-arch GHCR images, SBOMs, provenance, CLI archives, and OCI chart publishing.
- Session cap (`sessions.max_concurrent`) and per-trigger webhook rate limits; both answer `429` with `Retry-After`.
- `sessions.retention` expires finished sessions from memory and releases their thread state.
- `/readyz` reports lifecycle state instead of always returning ready.
- S3 artifact export can use the default AWS credential chain, including IAM roles for service accounts.
- `sessions.connect_timeout` fails a session whose runtime never reaches the control plane, so a stuck container does not hold a capacity slot until TTL.
- Artifact metadata outlives session retention, so downloads keep working after a session leaves the list.
- Durable webhook queue with `memory`, `bbolt`, and Redis-protocol backends, delivery dedupe, retry backoff, dead-job counting, and `GET /api/v1/queue`.
- Dead-letter tooling: list buried jobs, inspect one, retry it with a fresh attempt count, or delete it.
- Job-to-session correlation: `trigger.job_id` on the session and `GET /api/v1/queue/jobs/{id}` backed by a `queue.tombstone_ttl` record.
- `queue` configuration block with `max_jobs`, `max_attempts`, `retry_base`, `visibility_timeout`, `dedupe_ttl`, and `poll_interval`.
- Helm `persistence` option that puts the queue database on a PersistentVolume.
- Turn step journal (`internal/journal`) with bbolt and in-memory stores. Each `user`, `llm`, `tool:<name>`, and `assistant` step records its input, output, error, and resulting `conversation.jsonl` length.
- Internal journal endpoints (`POST` and `GET /internal/v1/sessions/{id}/journal`) authenticated by the session token.
- Session resume: the runtime always checks the journal on startup, truncates `conversation.jsonl` to the last journaled step, rebuilds the turn event from the journal, and executes only missing steps. A replacement needs no configuration change, so the ConfigMap is no longer updated for it.
- Replacement containers: a non-terminal pod failure or disappearance starts a new pod with the same session, Secret, ConfigMap, NetworkPolicy, and workspace claim, up to `sessions.max_restarts` (default `2`). The local backend restarts the child in the same state directory.
- `sessions.persistent_workspace` (default `true`) and one per-session PVC, `mayfly-<id>-workspace`, mounted at `/workspace` and `/artifacts` through subPaths. The claim is deleted during cleanup.
- `sessions.max_restarts` and `journal` configuration blocks.
- Control-plane restart recovery restores the last journaled turn to the thread with its step keys and publishes step events that were recorded in the journal.
- Runtime retries transient model requests, so a control-plane replacement does not end an in-flight turn. Each step has a five-minute retry budget; after it the runtime exits and a replacement resumes.
- Optional `step_key` on session events; the hub drops duplicates so a re-executed step does not post the same tool or assistant message twice.
- Adopted sessions reserve their hub sequence in the journal, in blocks of 1000, so a restarted control plane never reuses a turn key. The runtime also rejects a journaled turn whose recorded user event is not the message it received, and compares step inputs and step numbers during replay.
- Labelled session objects whose pod is gone are garbage-collected at adoption instead of leaking their Secret, ConfigMap, network policy, and claim. A session that still has all three resumable objects gets a replacement pod instead, which covers a control plane that stops between deleting a failed pod and starting its replacement.
- `runtime.storage_class` selects the workspace claim's StorageClass. The claim is now sized as `workspace_limit + artifact_volume_limit`, because the bundle is staged on the same volume.
- End-to-end tests for forced and graceful pod deletion and control-plane replacement mid-turn, and a local SIGKILL/resume integration test.
- Declarative `http.json` sources: templated requests, pagination, fanout over a parent document's URL fields, JSON path projection with wildcards and aliases, field filters, provider change tracking with diff truncation, retries, and item limits. Provider knowledge is bundle configuration, not Go code.
- `requiredEnv` on a connection or source: a missing credential stops startup and names the definition instead of reaching the provider as an empty header.
- Project bundles: one file can hold agents, schedules, connections, and sources. `shared` and `agent:<name>` scopes, and an RFC 7386 `extends` merge with no silent duplicate names.
- Schedules: a five-field UTC cron expression on an agent manifest, `triggerOn` for `changed` and `new`, a per-schedule TTL, and a prompt template over the run totals, changed documents, and errors.
- One run artifact per scheduled run at `runs/<schedule>/<run id>.json`, readable by the session through the artifact tool, with every document and its stored diff (already cut to `maxLines` and `maxLineChars`). The prompt receives at most 8 KiB per diff and 32 KiB of changes, plus a fixed untrusted-content notice.
- Cron slot dedupe through a delivery key, a bbolt watermark at `sources.state_path`, and a single-slot catch-up within seven days.
- `sources` configuration block: `state_path`, `max_artifact_bytes`, `concurrency`, `timeout` (one source step, default 15m), and `job_timeout` (one schedule job, default 30m).
- Queue lease renewal: a running job's lease is extended every third of `queue.visibility_timeout`, and each job kind has its own deadline.
- A retried schedule job reuses its run artifact instead of fetching again, and `CreateOptions.IdempotencyKey` keeps a retry from starting a second session.
- Template `env` allowlist: a template reads only variables declared in `requiredEnv` or `optionalEnv` on its connection, source, or schedule. `MAYFLY_*` and control-plane secrets are never readable.
- `allowPrivate` on a connection. `allowHTTP` no longer turns off the private-address guard, and NAT64 prefixes are blocked.
- `journal.max_entry_bytes` and `journal.max_session_bytes`, and a per-turn step bound.
- An optional `mayfly-bundles` ConfigMap mounted at `/etc/mayfly-bundles` for operator-owned bundles that a redeploy does not replace.
- `GET /api/v1/schedules` and `POST /api/v1/schedules/{name}/run`. A queued run is polled with `GET /api/v1/queue/jobs/{id}`.
- `mayflyd -check` loads the config and project bundle, prints the resolved agents, schedules, and source plans, and exits without starting servers.
- Kubernetes and Helm options for the project bundle and the `mayfly-sources` provider secret.

### Known limitations

Historical: these describe 0.1.0, and many no longer apply. See the README for current limitations.

- The control plane runs one replica. Session records and thread history are in memory; artifacts are durable. Finished sessions are dropped after `sessions.retention`.
- Single tenant. There is no SSO or per-user authorization, and no general audit log. The tool gateway logs one record per non-built-in tool call (session, agent, tool, placement, idempotency key, argument hash, outcome), without arguments or results. Built-in tools, API requests, and operator actions are not audited.
- The admin token is a shared bearer token. The web UI stores it in browser localStorage.
- No TLS or ingress authentication is provided; put Mayfly behind an authenticated ingress.
- Native Anthropic and Bedrock APIs are not implemented. Use LiteLLM.
- Per-agent provider credentials and LiteLLM virtual keys are not supported.
- Remote skill archives are fetched at control-plane startup. There is no cache; private GitHub archive redirects may drop authorization headers.
- Harness images and the session runtime protocol are documented but should be treated as experimental in 0.x.
- Image pull secrets must be configured explicitly (`runtime.image_pull_secrets`); no registry credentials are discovered automatically.
- No Prometheus metrics or tracing endpoint; structured logs only.
- No OpenAPI schema. The HTTP API is documented manually and may change in 0.x.
- No artifact encryption, image signing, or admission policy is provided by the platform itself.
- Exactly-once external side effects hold for tools the gateway grants. Built-in tools are outside the ledger: a `run_command` that was executing when the container died can run again.
- Streaming assistant deltas are not journaled, so a retried step can show duplicate deltas.
- The journal keeps every turn of an active session until it finalizes, up to `journal.max_session_bytes`. A session that reaches the quota can no longer journal steps, so a crash after that point cannot resume the turn.
- An alternate harness bypasses the tool gateway through `* /internal/v1/mcp/{server}`, so its MCP calls have no ledger record and can repeat after a crash.
- Plugins are trusted operator code and are not sandboxed beyond the pod security context. Do not load a plugin you would not run as a cluster workload.

### Security

- Sessions receive one scoped token that expires with the session.
- LLM and MCP credentials are injected by the control plane.
- Sidecar and service plugin secrets stay outside the agent container. An inline plugin's secrets are files in the agent container, so an agent with `allowShell` cannot select such a plugin.
- Sidecar calls carry a short-lived token signed with the session's `gateway-key`, which is mounted only into sidecars. Service calls carry a token signed with the per-plugin key in `mayfly-gateway-<name>`.
- The default NetworkPolicy requires a CNI that enforces it. The e2e suite verifies enforcement.

[1.0.0-rc.9]: https://github.com/hayfever/mayfly/releases/tag/v1.0.0-rc.9
[1.0.0-rc.8]: https://github.com/hayfever/mayfly/releases/tag/v1.0.0-rc.8
[1.0.0-rc.7]: https://github.com/hayfever/mayfly/releases/tag/v1.0.0-rc.7
[1.0.0-rc.6]: https://github.com/hayfever/mayfly/releases/tag/v1.0.0-rc.6
[1.0.0-rc.5]: https://github.com/hayfever/mayfly/releases/tag/v1.0.0-rc.5
[1.0.0-rc.4]: https://github.com/hayfever/mayfly/releases/tag/v1.0.0-rc.4
[1.0.0-rc.3]: https://github.com/hayfever/mayfly/releases/tag/v1.0.0-rc.3
[1.0.0-rc.2]: https://github.com/hayfever/mayfly/releases/tag/v1.0.0-rc.2
[1.0.0-rc.1]: https://github.com/hayfever/mayfly/releases/tag/v1.0.0-rc.1
[0.3.0]: https://github.com/hayfever/mayfly/releases/tag/v0.3.0
[0.2.0]: https://github.com/hayfever/mayfly/releases/tag/v0.2.0
[0.1.0]: https://github.com/hayfever/mayfly/releases/tag/v0.1.0-rc.2
