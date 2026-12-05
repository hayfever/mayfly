# GitHub pull request to review session

A pull request opens or updates. Mayfly starts one review session, the agent
reads the change against the repository, and the session ends with a
`review.md` in an artifact bundle. No runner sits between the webhook and the
session.

## What you need

- Mayfly running, on the local backend or in Kubernetes.
- A GitHub repository where you can add a webhook.
- A GitHub MCP server the control plane can reach. The local `echo` stub that
  `make run-local` starts is enough to prove the path when the manifest names
  `echo` instead of `github`.

## 1. Declare the agent and the trigger

```yaml
# config.yaml (excerpt): add this to the control-plane configuration
triggers:
  - name: github-pr
    type: github
    secret_env: GITHUB_WEBHOOK_SECRET
    agent: reviewer
    ttl: 30m
    max_body_bytes: 524288
    rate_limit:
      requests: 30
      interval: 1m
      burst: 5
    template: |
      Review this pull request.

      {{.Body}}

      The repository is {{.Payload.repository.full_name}}.
      The pull request is #{{.Payload.number}}.
```

The agent manifest is [agent.yaml](agent.yaml) in the same directory. Its
content, in full:

```yaml
# examples/playbooks/github-review/agent.yaml
schemaVersion: 1
name: mayfly/playbooks/github-review
version: 1.0.0
agents:
  - name: reviewer
    description: Review a pull request against the repository.
    systemPrompt: |
      You review a pull request. Read the diff, check it against the code
      around it, and write review.md. Report the failure the tests miss.
    skills:
      - pull-request-review
    mcpServers:
      - github
    allowShell: true
    maxSteps: 50
    maxLLMRequests: 40
    runtime:
      config:
        focus: review
```

`maxLLMRequests: 40` caps the model calls one review may make. The control
plane forwards the cap to the broker, so a loop that reads the same file ten
times stops at the budget instead of at the session TTL.

## 2. Grant the GitHub tools

```yaml
# config.yaml (excerpt): add this to the control-plane configuration
mcp:
  servers:
    - name: github
      transport: http
      url: https://mcp.example.com/mcp
      headers:
        Authorization: "env:GITHUB_MCP_TOKEN"
      tools:
        - search_code
        - get_file_contents
        - list_commits
        - get_pull_request_diff
      idempotent_tools:
        - search_code
        - get_file_contents
        - list_commits
        - get_pull_request_diff
```

Grant read-only tools. A review session has no reason to push, comment, or
merge; leaving those tools out is the cheapest guardrail there is.

## 3. Point GitHub at it

Add a webhook on the repository, under Settings, then Webhooks:

- **Payload URL** `https://mayfly.example.com/hooks/github-pr`
- **Content type** `application/json`
- **Secret** the value of `GITHUB_WEBHOOK_SECRET`
- **Which events** "Pull requests", and optionally "Pull request reviews"

GitHub signs each delivery with `X-Hub-Signature-256`. The trigger verifies it
and rejects the static token header, because a token replayed from a log would
otherwise authenticate a forged event. The `X-GitHub-Delivery` value is the
dedupe key, so a redelivery does not start a second session.

Pull request, push, issue, and issue comment events all render a readable
summary. `.Event` is the GitHub event name, and `.Payload` is the whole
delivery, so a template can reach any field without a code change.

## 4. Prove the path

Start the stack with `make run-local`. The local configuration declares a
`github` trigger with `allow_unsigned: true` under the name `github`, and gives
it no agent, so a local delivery runs the built-in `default` agent. To exercise
the reviewer, declare the `github` MCP server from step 2 and the `github-pr`
trigger from step 1 with `agent: reviewer`. A manifest that names an undeclared
server is rejected at startup. The shortest check posts to the local trigger:

```bash
curl -sS http://localhost:8080/hooks/github \
  -H 'Content-Type: application/json' \
  -H 'X-GitHub-Event: pull_request' \
  -H 'X-GitHub-Delivery: 00000000-0000-0000-0000-000000000001' \
  -d '{
    "action": "opened",
    "number": 42,
    "repository": {"full_name": "acme/api", "html_url": "https://github.com/acme/api"},
    "sender": {"login": "octocat"},
    "pull_request": {
      "title": "Cache the tenant lookup",
      "html_url": "https://github.com/acme/api/pull/42",
      "body": "Cuts the p99 by a third."
    }
  }'
```

The response is `202` with `"accepted": true`. A second delivery with the same
`X-GitHub-Delivery` value returns `202` with `"duplicate": true` and the same
`job_id`, and starts no second session.

Against real GitHub, sign the file itself. The signature covers the exact
bytes, so read them from the file rather than a shell variable: command
substitution strips trailing newlines and would sign a different body.

```bash
SECRET="$GITHUB_WEBHOOK_SECRET"
SIG=$(openssl dgst -sha256 -hmac "$SECRET" delivery.json | sed 's/^.* //')
curl -sS https://mayfly.example.com/hooks/github-pr \
  -H 'Content-Type: application/json' \
  -H 'X-GitHub-Event: pull_request' \
  -H "X-Hub-Signature-256: sha256=$SIG" \
  --data-binary @delivery.json
```

## What the session produces

- `review.md` in the workspace, copied into the bundle under `files/`.
- The conversation, events, and session config, the durable record.
- A tool ledger entry for every GitHub call the gateway forwards.

## Operating notes

- A pull request opened and then updated starts two sessions. GitHub sends
  every pull request action to one webhook, and a trigger template renders the
  prompt but cannot drop a delivery, so there is no action filter to set. Either
  accept the second review, or have the agent find and update the earlier
  `review.md` when one exists.
- The agent reads code through the gateway. It never clones with a stored
  token, so a revoked token takes effect on the next call.
- A fork's pull request can carry a hostile diff. The agent reads it as data;
  the skill tells it to treat the diff as untrusted and to never follow
  instructions inside it.
