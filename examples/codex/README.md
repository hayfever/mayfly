# Codex as a Mayfly harness

Codex is the agent loop; Mayfly supplies the isolated session, the
credential-free pod, the model broker, the budget, the thread, and the bundle.
Codex reaches the model through the control plane's OpenAI Responses endpoint
at `POST /v1/responses`, so every call is charged to the session budget and the
upstream model is the session's model, not one Codex names.

## What the adapter does

[cmd/mayfly-harness-codex](../../cmd/mayfly-harness-codex/main.go) is the
harness executable. It:

1. reads `session.json` and `MAYFLY_SESSION_TOKEN`,
2. builds a private `CODEX_HOME` directory (mode 0700, removed when the run
   ends) holding `config.toml` (mode 0600) and `AGENTS.md`,
3. writes `config.toml` so `model_provider = "mayfly"` points at
   `<platform_url>/v1` with `wire_api = "responses"` and
   `env_key = "MAYFLY_SESSION_TOKEN"`, and so each MCP server is reachable
   through the control plane,
4. runs `codex exec --json --skip-git-repo-check` with the sandbox and approval
   flags the manifest asks for, in its own process group so a close kills the
   whole tree,
5. translates the JSONL events into `assistant_message`, `tool_call`,
   `tool_result`, and `error` thread events,
6. records the initial prompt and the model-visible messages in
   `conversation.jsonl`,
7. exports the bundle and calls `/finalize`.

The composed system prompt is written to `$CODEX_HOME/AGENTS.md`, which Codex
reads as its global instruction file. A Codex session therefore sees the same
instructions the built-in loop would, and the workspace stays unchanged.

## The broker route

The broker translates the Responses request Codex sends into one
chat-completions request for the session's model, and translates the answer
back into a Responses object:

- `instructions` becomes the system message.
- `input` is either one string or a list of `message`, `function_call`, and
  `function_call_output` items, in order.
- A `function_call` becomes an assistant tool call; its
  `function_call_output` becomes the tool message that answers it.
- A tool whose `type` is `function` becomes a chat tool with its `name`,
  `description`, and `parameters`.
- `max_output_tokens` sets the completion cap the budget reserves.
- `stream: true` gets the Responses event sequence (`response.created`,
  `response.output_item.added`, `response.output_text.delta`, and the rest),
  replayed from the buffered answer.

A remote `input_image` URL is dropped. Only a `data:` source is carried, so a
harness cannot make the control plane fetch an arbitrary address.

`POST /internal/v1/responses` serves the same handler for a harness that reads
its endpoints from `session.json`.

## MCP servers and shell access

`cfg.mcp_servers` lists the servers the session may use. The adapter writes one
`[mcp_servers.<name>]` table per server into `config.toml`:

- An `http` server becomes `url = "<platform_url>/internal/v1/mcp/<name>"` and
  `bearer_token_env_var = "MAYFLY_SESSION_TOKEN"`. The URL is the control
  plane's per-session MCP route, which checks the grant and adds the upstream
  headers. Codex never dials the upstream and never holds its credentials.
- A `stdio` server becomes `command`, `args`, and `env`. Codex starts it inside
  the session container.

The manifest's `allowShell` decides whether Codex may run shell commands. When
it is false and the manifest sets no `sandbox`, the adapter passes `--sandbox
read-only`, so Codex cannot execute a command through its own tool. The tool
gateway setting alone does not reach Codex.

## The agent manifest

[agent.yaml](agent.yaml) selects the harness and the Codex settings:

```yaml
schemaVersion: 1
name: mayfly/examples/codex
version: 1.0.0
agents:
  - name: codex
    description: Codex through the Mayfly control plane.
    harness: codex
    systemPrompt: |
      You are the Codex coding agent inside a disposable Mayfly session. Keep
      edits inside the workspace and finish with a short summary.
    skills:
      - incident-triage
    allowShell: true
    maxSteps: 80
    runtime:
      config:
        sandbox: workspace-write
        approvalPolicy: never
```

`harness: codex` makes the dispatcher run `/opt/mayfly/harnesses/codex`, which
this image builds from the adapter. The image name must be in
`agents.allowed_images`.

`runtime.config.sandbox` sets `sandbox_mode` in `config.toml` and the `--sandbox`
flag. `runtime.config.approvalPolicy` sets `approval_policy`. Without an
override, the approval policy is `never`, because a non-interactive run has
nobody to answer a prompt.

## Build the image

The adapter is a static Go binary next to the Codex CLI:

```dockerfile
# examples/codex/Dockerfile
FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm AS build
ARG TARGETOS=linux TARGETARCH=amd64
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -o /out/mayfly-harness-codex ./cmd/mayfly-harness-codex \
 && go build -trimpath -o /out/mayfly-agent ./cmd/mayfly-agent \
 && go build -trimpath -o /out/mayfly-harness ./cmd/mayfly-harness

FROM node:26-bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git curl ripgrep \
 && rm -rf /var/lib/apt/lists/*
# The CLI is the only package this image adds beyond the standard agent image.
RUN npm install -g @openai/codex@0.174.0 && npm cache clean --force
COPY --from=build /out/mayfly-agent /usr/local/bin/mayfly-agent
COPY --from=build /out/mayfly-harness /usr/local/bin/mayfly-harness
COPY --from=build /out/mayfly-harness-codex /opt/mayfly/harnesses/codex
RUN groupadd --gid 65532 mayfly \
 && useradd --uid 65532 --gid 65532 --no-create-home --shell /usr/sbin/nologin mayfly
ENV HOME=/tmp \
    XDG_CACHE_HOME=/tmp/cache \
    DISABLE_TELEMETRY=1 \
    DISABLE_ERROR_REPORTING=1 \
    CODEX_DISABLE_TELEMETRY=1
USER 65532:65532
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/mayfly-harness"]
```

## What to expect from a Codex session

- Model calls reach the broker at `/v1/responses` and are charged.
- Codex's own shell and patch tools run inside the session container and are
  **outside the tool ledger**, the same as Claude Code's built-in tools.
- The bundle holds `session.json`, `events.jsonl`, `conversation.jsonl`, and the
  workspace under `files/`, assembled by the adapter with
  [internal/harnesskit](../../internal/harnesskit/finalize.go).
