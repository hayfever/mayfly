# Agents

An agent manifest is a bundle file that declares one or more selectable agents. It can also select a runtime image. The control plane parses manifests and builds session configuration; it never executes their code.

Agent manifests share a bundle with plugin manifests. A plugin adds custom tools to a session; see [plugins.md](plugins.md).

## Select an agent

```bash
./bin/mayfly agents
./bin/mayfly run --agent triage --prompt "Triage the checkout outage"
```

```json
{"agent": "triage", "prompt": "Triage the checkout outage"}
```

```yaml
triggers:
  - name: github
    type: github
    agent: triage
```

The web UI shows the same list in the create dialog.

Empty `agent` selects the agent marked `default: true` in a manifest, otherwise the built-in `default` agent. A request that names an unknown agent is rejected.

## Manifest

```yaml
schemaVersion: 1
name: acme/agents
version: 1.0.0
agents:
  - name: triage
    description: Incident triage with evidence and impact.
    systemPrompt: |
      You are the triage agent. Investigate before you recommend.
    skills:
      - incident-triage
    mcpServers:
      - github
    allowShell: true
    maxSteps: 40
    maxHistoryMessages: 120
    oneShot: true
    runtime:
      env:
        MAYFLY_AGENT_EXAMPLE: triage
      config:
        triage: true
    default: false
```

| Field | Meaning |
|---|---|
| `schemaVersion` | Must be `1` |
| `name`, `version` | Manifest identity, not the agent name |
| `agents[].name` | Selection name; lowercase letters, digits, dot, underscore, hyphen |
| `description` | UI and list text |
| `harness` | Agent loop executable name inside the image. Empty means `mayfly` |
| `model` | Model override; must pass `llm.allow_models` |
| `systemPrompt` | Inline prompt template |
| `systemPromptFile` | Prompt template file relative to the manifest; mutually exclusive with `systemPrompt` |
| `skills` | Skill names from the global registry (local directories or verified remote sources) |
| `mcpServers` | MCP server names from the global MCP registry |
| `plugins` | Plugin names from the bundle's `plugins/` directory. Plugins need the built-in harness. See [plugins.md](plugins.md) |
| `allowShell` | Enables the `run_command` tool for this agent; overrides `sessions.allow_shell` |
| `maxSteps` | Model/tool iterations per user message |
| `maxLLMTokens` | Prompt and completion token budget for a session of this agent. `0` keeps `sessions.max_llm_tokens` |
| `maxLLMRequests` | Forwarded model call budget for a session of this agent. `0` keeps `sessions.max_llm_requests` |
| `maxHistoryMessages` | Messages sent to the model |
| `oneShot` | Close each session of this agent once its first turn finishes, without waiting for `sessions.idle_timeout` or the TTL. `false` and an omitted key keep a normal session. An explicit `one_shot` in a create request or a webhook payload wins over this value |
| `runtime` | Optional harness image, command, environment, and harness-specific config |
| `default` | At most one agent across all manifests may be default |
| `schedules` | Scheduled source runs bound to this agent. See [sources.md](sources.md) |

Unknown fields are rejected. Duplicate agent names are rejected. `default` is reserved for the built-in agent.

## Schedules

A schedule runs a source chain on a cron expression and starts one session when the result is material:

```yaml
agents:
  - name: page-watch
    systemPrompt: ...
    schedules:
      - name: page-watch
        cron: "0 7 * * *"
        timezone: America/Chicago
        source: watch-pages
        ttl: 30m
        triggerOn: [changed]
        optionalEnv: [WATCH_CONTEXT]
        context: '{{ env "WATCH_CONTEXT" }}'
        title: "Page watch {{ .Date }}"
        prompt: |
          {{ range .Changes }}{{ .Name }} {{ .Label }}
          {{ .Diff }}{{ end }}
```

A schedule names a source from the same bundle, a five-field cron expression, an optional IANA time zone (UTC when omitted), and the prompt the session receives. The control plane writes a run artifact for every run and starts a session only when the change totals match `triggerOn`. A schedule template can call `env` only for a variable listed in the schedule's `requiredEnv` or `optionalEnv`; anything else fails at startup. Sources, connections, the environment allowlist, and prompt data are documented in [sources.md](sources.md).

## Harness selection

The standard agent image runs `/usr/local/bin/mayfly-harness` as its entrypoint. The dispatcher reads `harness` from `session.json`:

- empty or `mayfly` → `/usr/local/bin/mayfly-agent` (built-in Go loop),
- `pi` → `/opt/mayfly/harnesses/pi`,
- any named harness → `/opt/mayfly/harnesses/<name>`.

Set `MAYFLY_HARNESS_DIR` to change the directory. The image builder places harness executables there.

A selected harness that is missing or not executable fails with exit code 127. It never silently falls back to Mayfly. Falling back when no harness is selected is intentional; falling back when a requested harness is broken hides a deployment mistake.

`runtime.command` overrides the image entrypoint and bypasses the dispatcher. Do not combine it with `harness` unless you know the command implements the full session protocol.

One image can contain Mayfly plus several harnesses. No per-agent image is required.

## Runtime block

| Field | Meaning |
|---|---|
| `runtime.image` | Optional image override; omit to use the shared global image |
| `runtime.protocol` | Session runtime protocol; must be `1` |
| `runtime.command` | Container command; bypasses the harness dispatcher |
| `runtime.args` | Arguments forwarded to the dispatcher and then to the selected harness |
| `runtime.env` | Literal environment variables. `MAYFLY_SESSION_TOKEN` and `MAYFLY_CONFIG` are reserved |
| `runtime.config` | Arbitrary JSON passed to the harness as `agent_config` in `session.json` |

```yaml
harness: pi
runtime:
  args: ["--mode", "rpc"]
  env:
    PI_LOG_LEVEL: info
  config:
    thinking: high
    maxTurns: 80
```

The built-in runtime ignores `runtime.config`. An alternate harness reads it from `session.json`. Environment values and runtime config are visible in the pod spec or ConfigMap; do not put secrets there. Use the LLM/MCP proxies or a harness that mounts secrets deliberately.

The local backend ignores `harness`, `image`, `command`, and `args`; it runs `runtime.agent_binary` directly. It applies `env` and `config`. Selecting a non-Mayfly harness with the local backend fails because the dispatcher is not involved.

## Selecting Pi

Build one agent image that contains Mayfly and the Pi adapter at `/opt/mayfly/harnesses/pi`, built from `cmd/mayfly-harness-pi`. Then declare the agent:

```yaml
agents:
  - name: pi
    harness: pi
    description: Pi coding agent.
    skills: [incident-triage]
    runtime:
      config:
        thinking: high
```

Add the manifest under `agents.dirs` and restart `mayflyd`:

```bash
./bin/mayfly run --agent pi --prompt "Fix the failing deploy"
```

[examples/pi-agent](../examples/pi-agent/README.md) has the manifest and the Dockerfile. The manifest is not loaded by default.

The adapter is responsible for the session contract: read `session.json` and `MAYFLY_SESSION_TOKEN`, consume the inbox, emit events, use the LLM/MCP proxies, write the workspace, upload the artifact, and finalize.

## Prompt templates

The prompt is a Go `text/template` with these fields:

```text
.SessionID  .Title  .Agent  .Harness  .Model  .Trigger  .Now
```

`.Trigger` has `Kind`, `Name`, `Event`, `Delivery`, `JobID`, and `Actor`.

A custom prompt replaces the built-in persona. The runtime appends the standard environment and rules block, then every selected skill.

```markdown
You are the {{.Agent}} agent for {{.Title}}.
```

## Precedence

```text
request model      > agent model      > llm.model
request skills     > agent skills     > skills.default
request mcp_servers> agent mcpServers > default non-opt-in MCP servers
agent allowShell   > sessions.allow_shell
agent maxSteps     > sessions.max_steps
agent maxLLMTokens > sessions.max_llm_tokens
agent maxLLMRequests > sessions.max_llm_requests
agent maxHistory   > sessions.max_history_messages
```

A model budget override may be lower or higher than the global value. `0`
inherits the global value. The manifest is rejected if any of these fields is
negative.

Request skills and MCP servers replace the agent lists when non-empty. They do not append. Unknown names are rejected. Plugins have no request or trigger override: only the agent manifest selects them.

## Discovery

```yaml
agents:
  dirs: [./agents]
  allowed_images:
    - mayfly-agent:*
    - ghcr.io/acme/*
```

All `.yaml`, `.yml`, and `.json` files under the directories are parsed. Hidden directories are skipped so Kubernetes ConfigMap mounts work. A manifest may declare several agents. Manifests load at control-plane startup; restart `mayflyd` after changing them. Sessions are short-lived, so there is no hot reload.

`allowed_images` uses `path.Match` globs. An empty list allows any image declared in a manifest, including plugin images. Keep it non-empty in shared clusters and pin images by digest.

A bundle also carries plugin manifests under `plugins/<name>/plugin.yaml`. They are loaded by the same project loader and checked for the same scope owners.

## Harness contract

A harness runs inside the session image and implements runtime protocol 1:

- read the mounted `session.json` and `MAYFLY_SESSION_TOKEN`,
- consume `GET /internal/v1/sessions/{id}/inbox`,
- post assistant/tool events to `/events`,
- use the LLM and MCP proxy endpoints,
- upload a tar.gz bundle to `/artifacts`, then call `/finalize`.

The standard image entrypoint is `/usr/local/bin/mayfly-harness`. It selects `/opt/mayfly/harnesses/<name>` or falls back to the built-in `/usr/local/bin/mayfly-agent`. A custom image must include the dispatcher and the harness executables it declares.

The session gets the same pod security context, NetworkPolicy, session token, and workspace mounts regardless of harness. It never receives LLM, MCP, or object-store credentials.

The local backend ignores `harness`, `image`, `command`, and `args` and runs `runtime.agent_binary`. Selecting a non-Mayfly harness locally fails because the dispatcher is not involved.

Do not run arbitrary agent code in `mayflyd`.

## Third-party harnesses

A popular coding agent is a harness executable in the session image, not a
reimplementation. It reads `session.json`, keeps its own loop, and reaches the
control plane through the same session token as the built-in loop. Three
adapters ship, each with a Dockerfile:

| Harness | Speaks | Adapter | Endpoint it points at |
|---|---|---|---|
| `claude` | Anthropic Messages API | `cmd/mayfly-harness-claude` | `ANTHROPIC_BASE_URL` = the control plane, `POST /v1/messages` |
| `codex` | OpenAI Responses API | `cmd/mayfly-harness-codex` | `OPENAI_BASE_URL` = the control plane, `POST /v1/responses` |
| `pi` | OpenAI chat completions | `cmd/mayfly-harness-pi` | `session.json` `llm_base_url`, already the broker |

Each adapter is a Go program that reads `session.json` and
`MAYFLY_SESSION_TOKEN`, drives the vendor CLI, translates its output into thread
events, exports the bundle through `internal/harnesskit`, and finalizes. Build
it in the agent image; `examples/claude-code`, `examples/codex`, and
`examples/pi-agent` carry the Dockerfiles.

### Why `/v1/messages` exists

Claude Code speaks the Anthropic Messages API and Mayfly's upstream is
OpenAI-compatible. The control plane translates one into the other at
`POST /v1/messages`, so a harness needs no translation shim of its own and no
second network path:

- The session token authenticates the request, exactly as it does for the
  built-in loop.
- The upstream model is the session's assigned model. A harness that names
  another model does not get it.
- The call is admitted and charged against the same per-session budget, so a
  third-party harness cannot spend more than its agent manifest allows.
- Text, tool calls, tool results, and base64 images are translated. A URL image
  source is dropped: fetching it would let a harness make the control plane dial
  an arbitrary address.
- A streamed request is served as Anthropic server-sent events built from one
  buffered upstream answer, so usage is charged exactly once. An answer larger
  than 8 MiB fails with a clear error instead of a truncated transcript.

The endpoint is outside `/api/v1` on purpose: the harness is the caller, not an
operator, and the route is not part of the operator API promise.

### Claude Code

An adapter at `/opt/mayfly/harnesses/claude` sets up the environment and runs
the bundled `claude` binary:

```yaml
# examples/claude-code/agent.yaml
agents:
  - name: claude
    harness: claude
    description: Claude Code through the Mayfly control plane.
    runtime:
      config:
        permissionMode: acceptEdits
        model: claude-sonnet-4-5
```

The adapter sets these in the child environment:

```text
ANTHROPIC_BASE_URL=<session.json platform_url>
ANTHROPIC_AUTH_TOKEN=<MAYFLY_SESSION_TOKEN>
CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
```

It runs `claude -p --output-format stream-json --verbose --system-prompt
<composed prompt>`, where the prompt is the one `harnesskit.SystemPrompt`
builds for the built-in loop: the agent persona, the runtime facts, and every
selected skill body. It translates the JSON stream into `assistant_message`,
`tool_call`, and `tool_result` events, watches the inbox for a close request,
and calls `harnesskit.Finalize`.

The adapter maps the session's MCP servers to Claude Code's own configuration:

- When `mcp_servers` is non-empty, it writes a JSON document with a top-level
  `mcpServers` map to a mode 0600 file in the temp directory and passes that
  path as `--mcp-config`. The file is removed when the run ends. It is never
  written to the workspace or the artifacts directory, so the session token it
  carries is never bundled.
- An `http` server becomes `{"type":"http","url":"<platform_url>/internal/v1/mcp/<name>","headers":{"Authorization":"Bearer <session token>"}}`.
  Claude Code reaches the control plane's per-session MCP route, and the
  gateway adds the upstream credentials.
- A `stdio` server becomes `{"type":"stdio","command":<command>,"args":<args>,"env":<env>}`.
  Claude Code starts it inside the session.
- When `allowShell` is false, the adapter passes `--disallowedTools Bash`.
  Claude Code's built-in Bash tool bypasses the tool gateway, so this is the
  only way the manifest's shell prohibition reaches it.

[examples/claude-code](../examples/claude-code/README.md) has the Dockerfile
and the build steps.

Claude Code's own built-in tools run inside the session and do not pass through
the gateway, so they are outside the tool ledger. Grant Claude Code's tools
through the agent's `allowShell` and MCP servers when the ledger matters. See the
limitation in [README.md](../README.md#known-limitations).

### Codex

Codex 0.169 and later accept only the OpenAI Responses API for a custom
provider, so the control plane serves that shape at `POST /v1/responses`. The
broker translates the Responses request into one chat-completions call for the
session's model and translates the answer back, including the streamed event
sequence.

An adapter at `/opt/mayfly/harnesses/codex` writes a private `CODEX_HOME` with
`config.toml` and `AGENTS.md`, sets `model_provider = "mayfly"` against
`<platform_url>/v1` with `wire_api = "responses"`, runs `codex exec --json`,
translates the JSONL into thread events, and finalizes the bundle.
[examples/codex](../examples/codex/README.md) has the manifest and the
Dockerfile; the adapter source is `cmd/mayfly-harness-codex`.

### Pi

Pi speaks the OpenAI chat-completions API, which is the broker's native shape,
so it needs no translation. An adapter at `/opt/mayfly/harnesses/pi` sets
`OPENAI_BASE_URL` to the session's `llm_base_url` and `OPENAI_API_KEY` to
`MAYFLY_SESSION_TOKEN`, runs Pi, and exports the bundle.
[examples/pi-agent](../examples/pi-agent/README.md) has the manifest and the
Dockerfile; the adapter source is `cmd/mayfly-harness-pi`.

## Failure behavior

- Unknown agent name: session creation fails with HTTP 400.
- Image not in `agents.allowed_images`: control-plane startup fails.
- Selected harness missing or not executable: the dispatcher exits 127 and the pod fails. The control plane starts a replacement up to `sessions.max_restarts`; after the last one it marks the session failed with the container reason, records an error event, and exports a partial artifact.
- Image cannot be pulled: the pull gets 30 seconds to recover. Invalid or unreadable container configuration is replaced at once. Either way, replacements stop at `sessions.max_restarts` and the session then fails with the container reason.
- Container exits without finalizing: a pod that exits successfully falls back after a 20-second grace and the session is marked failed. A failed pod is replaced while attempts remain. See [architecture.md](architecture.md#failure-handling).

Mayfly does not install harness packages or build images during a session. Kubernetes pulls the referenced image automatically. If the image is absent, not allowlisted, or the command inside it is missing, the session fails with the container reason. Build and publish the harness image once, then reference it by digest. Installing packages at session start would require mutable egress, a writable root filesystem, and trust in the package source; the session contract deliberately avoids that.

Set `runtime.image_pull_secrets` to the names of registry Secrets in the sessions namespace; Mayfly attaches them to every session pod. Per-agent pull secrets are not supported.

## Bundled example

[examples/agents/triage.yaml](../examples/agents/triage.yaml) selects the built-in runtime, the `incident-triage` skill, and a small `runtime.config` block. The local overlay mounts it at `/etc/mayfly-agents`.

[examples/pi-agent](../examples/pi-agent/README.md) shows an alternate harness with command, args, env, and config, plus its adapter and Dockerfile.

```bash
./bin/mayfly run --agent triage --prompt "Why did the deploy fail?"
```

## Limits

- No executable hooks in the control plane or Go runtime.
- Custom tools belong in plugins or MCP servers. See [plugins.md](plugins.md) and [mcp-and-skills.md](mcp-and-skills.md).
- Custom harnesses belong in runtime images.
- No package manager, hot reload, or plugin registry yet.
