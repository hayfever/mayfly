# GitHub pull request to review session

A pull request opens or updates. Mayfly starts one review session, the agent
reads the change against the repository, and the session ends with a
`review.md` in an artifact bundle. No runner sits between the webhook and the
session.

## What you need

- Mayfly running, on the local backend or in Kubernetes.
- A GitHub repository where you can add a webhook.
- A GitHub MCP server the control plane can reach, or the local `echo` stub for
  a dry run.

## 1. Declare the agent and the trigger

```yaml
# examples/playbooks/github-review/config.yaml (excerpt)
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

The agent manifest is in the same directory:

```yaml
# examples/playbooks/github-review/agent.yaml (excerpt)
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
```

## 2. Grant the GitHub tools

```yaml
# examples/playbooks/github-review/config.yaml (excerpt)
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

Add a webhook on the repository:

- **Payload URL** `https://mayfly.example.com/hooks/github-pr`
- **Content type** `application/json`
- **Secret** the value of `GITHUB_WEBHOOK_SECRET`
- **Which events** "Pull requests", and optionally "Pull request reviews"

GitHub signs each delivery with `X-Hub-Signature-256`. The trigger verifies it
and rejects the static token header, because a token replayed from a log would
otherwise authenticate a forged event. The delivery id is the dedupe key, so a
redelivery does not start a second session.

Pull request, push, issue, and issue comment events all render a readable
summary. `.Event` is the GitHub event name, and `.Payload` is the whole
delivery, so a template can reach any field without a code change.

## 4. Prove the path

Start the stack, then send a delivery. The local configuration declares a
`github` trigger with `allow_unsigned: true` under the name `github`; the
`github-pr` name below is the one this playbook adds in step 1. Either declare
that trigger or post to `/hooks/github` locally:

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

The response is `202`. A second delivery with the same id returns the first
job instead of starting a second session.

Against real GitHub, sign the body instead:

```bash
SECRET="$GITHUB_WEBHOOK_SECRET"
BODY=$(cat delivery.json)
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | sed 's/^.* //')
curl -sS https://mayfly.example.com/hooks/github-pr \
  -H 'Content-Type: application/json' \
  -H 'X-GitHub-Event: pull_request' \
  -H "X-Hub-Signature-256: sha256=$SIG" \
  --data-binary "$BODY"
```

## What the session produces

- `review.md` in the workspace, copied into the bundle under `files/`.
- The conversation, events, and session config, the durable record.
- A tool ledger entry for every GitHub call.

## Operating notes

- A pull request opened and then updated starts two sessions. Bind the trigger
  to the `opened` action with a template condition, or accept the second review.
- The agent reads code through the gateway. It never clones with a stored
  token, so a revoked token takes effect on the next call.
- A fork's pull request can carry a hostile diff. The agent reads it as data;
  the skill tells it to treat the diff as untrusted and to never follow
  instructions inside it.
