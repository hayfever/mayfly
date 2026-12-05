# Codex as a Mayfly harness

Codex can run as a Mayfly harness, but only a build that still speaks the OpenAI
**chat-completions** API. This example pins that requirement and says what to do
when a Codex release no longer meets it.

## The constraint

Mayfly's broker has one upstream shape: OpenAI chat completions, at
`POST /internal/v1/llm/chat/completions`. Codex 0.169 and later accept only the
**Responses** API for a custom provider; `wire_api = "chat"` is rejected at
startup:

```text
Error loading config.toml: `wire_api = "chat"` is no longer supported.
How to fix: set `wire_api = "responses"` in your provider config.
```

A Responses-only Codex build cannot reach the broker, so an adapter for it
would fail on its first model call. That is why this example ships no adapter:
a harness that silently produces an empty session is worse than one that is
documented as unsupported.

## Two paths that work

1. **Pin an older Codex.** A build that still allows `wire_api = "chat"` points
   at the broker. Set the provider in `~/.codex/config.toml` inside the image:

   ```toml
   model = "<session model>"
   model_provider = "mayfly"

   [model_providers.mayfly]
   name = "Mayfly"
   base_url = "<session.json platform_url>/internal/v1/llm"
   env_key = "MAYFLY_SESSION_TOKEN"
   wire_api = "chat"
   ```

   Codex sends `Authorization: Bearer $MAYFLY_SESSION_TOKEN`, which the broker
   accepts, and the call is charged against the session budget.

2. **Front the control plane with a Responses-to-chat translator.** Put a
   translator between Codex and the broker, as LiteLLM is put in front of a
   provider in [docs/providers.md](../../docs/providers.md). The translator
   converts the Responses request Codex sends into a chat-completions request
   and the chat answer back. The session token still authorizes the inner call,
   so the budget and the model pinning still apply.

The Anthropic adapter in [examples/claude-code](../claude-code/README.md) shows
the other shape: a harness whose wire protocol differs and whose translation
lives in the control plane, at `POST /v1/messages`. A Responses endpoint would be
the same kind of addition; it is not built here.

## The manifest

[agent.yaml](agent.yaml) declares the harness name and the runtime block a pinned
Codex build needs. It is not loaded by the default configuration.

## What to expect from a Codex session

- Model calls reach the broker and are charged.
- Codex's own shell, patch, and search tools run inside the session container and
  are **outside the tool ledger**, the same as Claude Code's built-in tools.
- The bundle holds `session.json`, `events.jsonl`, `conversation.jsonl`, and the
  workspace under `files/`, assembled by the adapter with
  [internal/harnesskit](../../internal/harnesskit/finalize.go).
