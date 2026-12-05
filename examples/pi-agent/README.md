# Pi as a Mayfly harness

Pi speaks the OpenAI chat-completions API, which is the broker's native shape.
Unlike Claude Code, it needs no translation: point it at the control plane's
model endpoint and the session token, and every call is charged against the
session budget.

## The manifest

[agent.yaml](agent.yaml) selects the harness:

```yaml
agents:
  - name: pi
    harness: pi
    description: Pi coding agent through a Mayfly runtime adapter.
    runtime:
      args: ["--mode", "rpc"]
      env:
        PI_LOG_LEVEL: info
      config:
        thinking: high
        maxTurns: 80
```

`harness: pi` makes the dispatcher run `/opt/mayfly/harnesses/pi`. That file is
the Pi adapter: it reads `session.json` and `MAYFLY_SESSION_TOKEN`, runs Pi
against the broker, translates Pi's output into thread events, and exports the
bundle. The adapter is not committed here because Pi's own CLI and protocol
change faster than this repository; the contract it must satisfy is in
[docs/agents.md](../../docs/agents.md#harness-contract), and
[internal/harnesskit](../../internal/harnesskit/finalize.go) supplies the
bundle export and finalize an adapter needs.

## Point Pi at the broker

The adapter sets these before it starts Pi:

```text
OPENAI_BASE_URL=<session.json llm_base_url>
OPENAI_API_KEY=<MAYFLY_SESSION_TOKEN>
```

`llm_base_url` is already the control plane's broker
(`<platform_url>/internal/v1/llm`). Pi's `--model` must be the session's model;
the broker rejects a request that names another one.

## Build the image

Add the Pi adapter at `/opt/mayfly/harnesses/pi` in an image built from this
repository, so the dispatcher and the workspace contract are the standard ones:

```dockerfile
# examples/pi-agent/Dockerfile
FROM golang:1.27.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -o /out/mayfly-harness ./cmd/mayfly-harness \
 && go build -trimpath -o /out/mayfly-agent ./cmd/mayfly-agent

FROM node:26-bookworm-slim
COPY --from=build /out/mayfly-harness /usr/local/bin/mayfly-harness
COPY --from=build /out/mayfly-agent /usr/local/bin/mayfly-agent
COPY ./pi-adapter /opt/mayfly/harnesses/pi
RUN chmod 0755 /opt/mayfly/harnesses/pi
USER 65532:65532
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/mayfly-harness"]
```

Then set `runtime.image` in the manifest and list the image in
`agents.allowed_images`.

## Run it

```bash
./bin/mayfly run --agent pi --prompt "Fix the failing deploy"
```

## What is and is not in the ledger

- Model calls are charged through the broker.
- Pi's own tools run inside the session container and are outside the tool
  ledger, the same as any alternate harness. Grant MCP servers when the ledger
  matters.
