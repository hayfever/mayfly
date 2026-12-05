# Pi as a Mayfly harness

Pi is the agent loop; Mayfly supplies the isolated session, the credential-free
pod, the model broker, the budget, the thread, and the bundle. Pi speaks the
OpenAI chat-completions API, so it reaches the model through the control
plane's broker. Every call is charged against the session budget and the
upstream model is the session's model, not one Pi names.

## What the adapter does

[cmd/mayfly-harness-pi](../../cmd/mayfly-harness-pi/main.go) is the harness
executable. It:

1. reads `session.json` and `MAYFLY_SESSION_TOKEN`,
2. creates a private agent directory (mode 0700, removed when the run ends)
   holding `models.json` (mode 0600),
3. writes `models.json` with one provider, `mayfly`, whose `baseUrl` is the
   session's `llm_base_url`, whose `api` is `openai-completions`, and whose
   `apiKey` is the name of the environment variable that holds the session
   token,
4. runs `pi --provider mayfly --model <model> --mode json --no-session` with
   the composed system prompt and an explicit tool allowlist, in its own
   process group so a close kills the whole tree,
5. translates the JSONL events into `assistant_message`, `tool_call`,
   `tool_result`, and `error` thread events,
6. records the initial prompt and the model-visible messages in
   `conversation.jsonl`,
7. exports the bundle and calls `/finalize`.

The composed system prompt carries the agent persona, the runtime facts, and
every selected skill body. Pi sees the same instructions the built-in loop
would.

## Point Pi at the broker

Pi has no global base-URL variable. It reads provider configuration from
`$PI_CODING_AGENT_DIR/models.json` (or `~/.pi/agent/models.json` when the
variable is unset). The adapter sets `PI_CODING_AGENT_DIR` to the private
directory and writes:

```json
{
  "providers": {
    "mayfly": {
      "baseUrl": "<session.json llm_base_url>",
      "api": "openai-completions",
      "apiKey": "MAYFLY_SESSION_TOKEN",
      "models": [{ "id": "<session model>", "name": "<session model>" }]
    }
  }
}
```

`llm_base_url` is already the control plane's broker. `apiKey` names the
environment variable rather than carrying the token, because Pi resolves a
value that matches an environment variable name at request time. The token is
therefore never written to disk, and the file never reaches the workspace or
the exported bundle.

Two settings follow the manifest:

- `runtime.config.thinking` becomes `--thinking <level>`. Pi clamps the level
  to the levels the selected model supports.
- `allowShell` decides whether `bash` is in `--tools`. When it is false, the
  allowlist is `read,grep,find,ls,edit,write`. Pi's own defaults include
  `bash`, so the adapter always passes the list explicitly.

Pi keeps no conversation when `--no-session` is set: the session lives in
memory for one prompt and then exits.

## The agent manifest

[agent.yaml](agent.yaml) selects the harness:

```yaml
schemaVersion: 1
name: acme/pi-agent
agents:
  - name: pi
    harness: pi
    description: Pi coding agent through a Mayfly runtime adapter.
    runtime:
      protocol: 1
      config:
        thinking: high
```

`harness: pi` makes the dispatcher run `/opt/mayfly/harnesses/pi`. Do not set
`runtime.args`: the adapter builds Pi's arguments itself, and a forwarded flag
would either duplicate or override them.

## Build the image

[Dockerfile](Dockerfile) builds the adapter as a static Go binary next to the
Pi CLI, pinned to `@mariozechner/pi-coding-agent@0.73.1`:

```bash
docker build -f examples/pi-agent/Dockerfile -t mayfly-pi:dev .
k3d image import mayfly-pi:dev -c mayfly
```

Add `mayfly-pi:dev` to `agents.allowed_images`, then reference it in the
manifest with `runtime.image: mayfly-pi:dev`.

The image sets `PI_OFFLINE=1` so Pi skips its version check and model catalog
refresh. The control plane is the only network destination the session may
reach.

## Run it

```bash
./bin/mayfly run --agent pi --prompt "Fix the failing deploy"
```

The web UI shows the live thread. Each tool call appears as a `tool_call`
event with its arguments, and the result attaches to it.

## What is and is not in the ledger

- Model calls are charged: every chat-completions request is admitted,
  forwarded, and charged against `sessions.max_llm_tokens` and
  `max_llm_requests`.
- Model credentials stay in the control plane. Pi holds only the session
  token, which authorizes its own session.
- Pi's built-in tools run inside the session container and do not pass through
  the tool gateway, so they are outside the tool ledger. The container
  isolation still applies, and the NetworkPolicy still bounds egress. When the
  ledger matters, keep the built-in tools out of the task.
- Pi 0.73.1 has no MCP support. MCP servers listed for a Pi agent have no
  effect until the image ships an extension that adds them.

## Failure behavior

- Pi exits non-zero, or a run ends on an errored assistant message: the adapter
  records an `error` event and finalizes the session failed.
- The control plane refuses a call over budget: Pi's request fails with a
  `429`, the adapter records the error, and the session still exports a bundle.
- The adapter exits without finalizing: the control plane starts a replacement
  up to `sessions.max_restarts`, then fails the session with a partial bundle.

## Version pinning

The image pins the CLI version. A Pi release that changes the `--mode json`
schema needs an adapter change; the tests in
[internal/harnesskit](../../internal/harnesskit/pi_test.go) pin the event
shapes the adapter reads, so a schema change fails a test instead of silently
producing an empty transcript.
