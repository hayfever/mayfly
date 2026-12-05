# Datadog alert to incident triage

A Datadog monitor fires. Mayfly starts one triage session per alert, the agent
investigates with the tools you granted it, and the session ends with a
`postmortem.html` and `postmortem.md` in an artifact bundle. Nothing runs
between alerts.

This playbook is the reference end-to-end setup: a webhook trigger, an agent
manifest, a skill, one tool grant, and the command that proves the path.

## What you need

- Mayfly running, on the local backend or in Kubernetes. `make run-local` starts
  the stubs for a first check.
- A Datadog account that can post a webhook.
- A model provider key, or the local stub for a dry run.

## 1. Declare the agent

Copy [triage.yaml](../agents/triage.yaml) into the directory named by
`agents.dirs`, then add the incident response skill next to the other skills.
The manifest below is the same agent with the trigger bound to it:

```yaml
# examples/playbooks/datadog-triage/agent.yaml
schemaVersion: 1
name: mayfly/playbooks/datadog-triage
version: 1.0.0
agents:
  - name: incident
    description: Investigate a Datadog alert and write an incident note.
    systemPrompt: |
      You are the Mayfly incident agent. The alert is already in your prompt.
      Investigate with the tools you were granted, write postmortem.md in the
      workspace, and finish with a one-paragraph summary.
    skills:
      - incident-response
    mcpServers:
      - github
    allowShell: true
    maxSteps: 60
    runtime:
      config:
        # Read by an alternate harness from session.json; ignored by the
        # built-in loop.
        focus: incident
```

`allowShell: true` is what lets the agent read the repository. Leave it off
when the agent has no business on the host; the tool list shrinks to the MCP
servers you name.

## 2. Declare the trigger

```yaml
# examples/playbooks/datadog-triage/config.yaml (excerpt)
triggers:
  - name: datadog-incident
    type: datadog
    secret_env: DATADOG_WEBHOOK_SECRET
    agent: incident
    ttl: 45m
    max_body_bytes: 262144
    rate_limit:
      requests: 30
      interval: 1m
      burst: 5
    template: |
      A Datadog monitor fired.

      {{.Body}}

      Alert type: {{.Event}}
      Dashboard: {{.URL}}

      Write postmortem.md when you are done.
```

`secret_env` names the variable that holds the shared secret. Datadog sends an
HMAC signature or the shared `X-Mayfly-Token` header; both are accepted.
`allow_unsigned` exists for local runs only and logs what it skipped.

The trigger is per monitor or per monitor group. A rate limit keeps an alert
storm from starting one session per flap; `burst` is what absorbs the first
minutes of a real incident.

## 3. Point Datadog at it

Create an integration webhook that posts to:

```text
https://mayfly.example.com/hooks/datadog-incident
```

Set the custom header `X-Mayfly-Token: $DATADOG_WEBHOOK_SECRET`, or enable the
webhook signature. Attach the integration to the monitor's notification
message with `@webhook-datadog-incident`.

The Datadog body carries `title`, `text`, `alert_type`, and `url`. The trigger
renders `.Body`, `.Event`, `.URL`, and the whole `.Payload` map, so a template
can reach any field Datadog sends without a code change.

## 4. Grant a tool

The agent can only call what the gateway grants. A read-only GitHub MCP server
is enough for a first version:

```yaml
# examples/playbooks/datadog-triage/config.yaml (excerpt)
mcp:
  servers:
    - name: github
      transport: http
      url: https://mcp.example.com/mcp
      headers:
        Authorization: "env:GITHUB_MCP_TOKEN"
      tools: [search_code, get_file_contents, list_commits]
      idempotent_tools: [search_code, get_file_contents, list_commits]
```

The header is resolved in the control plane. The session never sees the token,
and every call is written to the tool ledger before it reaches GitHub.

## 5. Prove the path

Start the stack, then send a plain POST. The local configuration declares a
`datadog` trigger with `allow_unsigned: true` under the name `datadog`; the
`datadog-incident` name below is the one this playbook adds to the config in
step 2. Either declare that trigger or post to `/hooks/datadog` locally:

```bash
curl -sS http://localhost:8080/hooks/datadog \
  -H 'Content-Type: application/json' \
  -d '{
    "title": "checkout latency p99 over 2s",
    "alert_type": "error",
    "text": "p99 latency is 2.4s for the last 10 minutes, up from 300ms.",
    "url": "https://app.datadoghq.com/dashboard/abc"
  }'
```

The response is `202` with the accepted job. Then:

```bash
./bin/mayfly sessions
./bin/mayfly transcript <id>
./bin/mayfly artifact <id> -o incident.tar.gz
tar tzf incident.tar.gz
```

Against a real Datadog webhook, sign the body instead of sending it plain:

```bash
SECRET="$DATADOG_WEBHOOK_SECRET"
BODY='{"title":"checkout latency","alert_type":"error","text":"p99 is 2.4s"}'
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" -hex | sed 's/^.* //')
curl -sS https://mayfly.example.com/hooks/datadog-incident \
  -H 'Content-Type: application/json' \
  -H "X-Mayfly-Signature-256: sha256=$SIG" \
  -d "$BODY"
```

A tampered body fails with `401` and writes one audit line.

## What the session produces

- A live thread in the web UI with every tool call and its arguments.
- `postmortem.md` in the workspace, copied into the bundle under `files/`.
- `conversation.jsonl`, `events.jsonl`, and `session.json`, the durable record.
- A tool ledger entry for every granted call, with the session id.

## Operating notes

- One session per alert. A flapping monitor that sends ten alerts starts ten
  sessions; dedupe in Datadog's notification rules or lower `rate_limit`.
- The trigger's `ttl` bounds the investigation. `45m` fits a real triage; a
  shorter value cuts the agent off mid-turn.
- A failed pod is replaced up to `sessions.max_restarts`; after that the session
  fails with the container reason and still exports a partial bundle.
- The agent never holds a model key or a GitHub token. Both stay in the control
  plane and are reached through the broker and the gateway.
