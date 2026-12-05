# Claude Code as a Mayfly harness

Claude Code is the agent loop; Mayfly supplies the isolated session, the
credential-free pod, the model broker, the budget, the thread, and the bundle.
Claude Code reaches the model through the control plane's Anthropic Messages
endpoint at `POST /v1/messages`, so every call is charged to the session budget
and the upstream model is the session's model, not one Claude Code names.

## What the adapter does

[cmd/mayfly-harness-claude](../../cmd/mayfly-harness-claude/main.go) is the
harness executable. It:

1. reads `session.json` and `MAYFLY_SESSION_TOKEN`,
2. runs `claude -p <prompt> --output-format stream-json --verbose` with
   `ANTHROPIC_BASE_URL` set to the control plane and `ANTHROPIC_AUTH_TOKEN` set
   to the session token,
3. passes the session's MCP servers with `--mcp-config` and denies the built-in
   Bash tool with `--disallowedTools Bash` when `allowShell` is false,
4. translates the `stream-json` lines into `assistant_message`, `tool_call`,
   `tool_result`, and `error` thread events,
5. records the initial prompt and the model-visible messages in
   `conversation.jsonl`,
6. exports the bundle and calls `/finalize`.

The session prompt is the agent manifest's prompt plus the environment and
skills block the control plane rendered, so Claude Code sees the same
instructions the built-in loop would.

## MCP servers and shell access

`cfg.mcp_servers` lists the servers the session may use. Claude Code reads its
server definitions from a JSON file, so the adapter builds one when the list is
not empty:

- The document has a top-level `mcpServers` map keyed by server name.
- An `http` server becomes `{"type":"http","url":"<platform_url>/internal/v1/mcp/<name>","headers":{"Authorization":"Bearer <session token>"}}`.
  The URL is the control plane's per-session MCP route, which checks the grant
  and adds the upstream headers. Claude Code never dials the upstream and never
  holds its credentials.
- A `stdio` server becomes `{"type":"stdio","command":<command>,"args":<args>,"env":<env>}`.
  Claude Code starts it inside the session container.
- The file is written with mode 0600 in the temp directory and removed when the
  run ends. It carries the session token, so it is never written to the
  workspace or the artifact directory the bundle exports.

The manifest's `allowShell` decides whether Claude Code may run shell commands.
When it is false, the adapter passes `--disallowedTools Bash`. The built-in Bash
tool does not call the tool gateway, so the adapter must deny it here; the
gateway setting alone does not reach Claude Code.

`allowShell: true` in [agent.yaml](agent.yaml) keeps Bash available for the
example agent. Set it to false for an agent that must not run shell commands.

## The agent manifest

[agent.yaml](agent.yaml) selects the harness and the Claude Code model:

```yaml
schemaVersion: 1
name: mayfly/examples/claude-code
version: 1.0.0
agents:
  - name: claude
    description: Claude Code through the Mayfly control plane.
    harness: claude
    systemPrompt: |
      You are working inside a disposable Mayfly session. Finish with a short
      summary of what you changed and why.
    skills:
      - incident-triage
    allowShell: true
    maxSteps: 60
    runtime:
      config:
        permissionMode: acceptEdits
```

`harness: claude` makes the dispatcher run
`/opt/mayfly/harnesses/claude`, which this image builds from the adapter. The
image name must be in `agents.allowed_images`.

## Build the image

The adapter is a static Go binary next to the Claude Code CLI:

```dockerfile
# examples/claude-code/Dockerfile
FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm AS build
ARG TARGETOS=linux TARGETARCH=amd64
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -o /out/mayfly-harness-claude ./cmd/mayfly-harness-claude \
 && go build -trimpath -o /out/mayfly-agent ./cmd/mayfly-agent \
 && go build -trimpath -o /out/mayfly-harness ./cmd/mayfly-harness

FROM node:26-bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git curl ripgrep \
 && rm -rf /var/lib/apt/lists/*
# The CLI is the only package this image adds beyond the standard agent image.
RUN npm install -g @anthropic-ai/claude-code@2.1.325 && npm cache clean --force
COPY --from=build /out/mayfly-agent /usr/local/bin/mayfly-agent
COPY --from=build /out/mayfly-harness /usr/local/bin/mayfly-harness
COPY --from=build /out/mayfly-harness-claude /opt/mayfly/harnesses/claude
RUN groupadd --gid 65532 mayfly \
 && useradd --uid 65532 --gid 65532 --no-create-home --shell /usr/sbin/nologin mayfly
ENV HOME=/tmp \
    XDG_CACHE_HOME=/tmp/cache \
    DISABLE_TELEMETRY=1 \
    DISABLE_ERROR_REPORTING=1 \
    CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
USER 65532:65532
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/mayfly-harness"]
```

```bash
docker build -f examples/claude-code/Dockerfile -t mayfly-claude:dev .
k3d image import mayfly-claude:dev -c mayfly
```

Add `mayfly-claude:dev` to `agents.allowed_images`, then reference it in the
manifest with `runtime.image: mayfly-claude:dev`.

## Run it

```bash
./bin/mayfly run --agent claude --prompt "Find the flaky test and fix it"
```

The web UI shows the live thread. Each tool call Claude Code makes appears as a
`tool_call` event with its arguments, and the result attaches to it.

## What is and is not in the ledger

- Model calls are charged: every `/v1/messages` request is admitted, forwarded,
  and charged against `sessions.max_llm_tokens` and `max_llm_requests`.
- Model and MCP credentials stay in the control plane. Claude Code holds only
  the session token, which authorizes its own session.
- Claude Code's built-in tools (Bash, Read, Write, Edit) run inside the session
  container and do not pass through the tool gateway, so they are **outside the
  tool ledger**. The container isolation still applies, and the NetworkPolicy
  still bounds egress. When the ledger matters, give the agent MCP servers and
  keep the built-in tools out of the task.

## Failure behavior

- Claude Code exits non-zero, or the `result` event carries `is_error`: the
  adapter records an `error` event and finalizes the session failed.
- The control plane refuses a call over budget: Claude Code gets an Anthropic
  `rate_limit_error`, records it, and the session still exports a bundle.
- The adapter exits without finalizing: the control plane starts a replacement
  up to `sessions.max_restarts`, then fails the session with a partial bundle.

## Version pinning

The image pins the CLI version. A Claude Code release that changes the
`stream-json` schema needs an adapter change; the tests in
[internal/harnesskit](../../internal/harnesskit/claude_test.go) pin the event
shapes the adapter reads, so a schema change shows up as a failing test rather
than a silent empty transcript.
