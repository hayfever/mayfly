# Scheduled source change to investigation

A documentation page, a pricing page, or a vendor changelog changes. A schedule
runs the source chain on a cron expression, and when the provider reports a
material change Mayfly starts one investigation session. A first run is a
baseline and starts nothing.

This playbook uses Firecrawl's change tracking as the source. Any provider that
reports a change status and a diff works the same way: the connection is a base
URL, the source is one HTTP request, and the change block names the fields.

## What you need

- Mayfly running, with `sources.state_path` set so a restart does not repeat a
  slot.
- A Firecrawl key, or any provider that returns `same`, `changed`, `new`, and
  `removed` statuses.
- A place to write the investigation note.

## 1. Declare the agent, the schedule, the connection, and the source

```yaml
# examples/playbooks/scheduled-source/config.yaml (excerpt)
schemaVersion: 1
name: mayfly/playbooks/scheduled-source
version: 1.0.0

agents:
  - name: watcher
    description: Investigate a change to a watched page.
    systemPrompt: |
      A page you watch has changed. Read the diff, decide what the change means
      for us, and write investigation.md. Quote the changed text.
    skills:
      - change-investigation
    allowShell: false
    schedules:
      - name: watch-pricing
        cron: "0 7 * * *"
        timezone: America/Chicago
        source: watch-pages
        ttl: 30m
        triggerOn: [changed]
        title: "Pricing change {{ .Date }}"
        prompt: |
          These watched pages changed:

          {{ range .Changes }}{{ .Name }} ({{ .Status }})
          {{ .URL }}
          {{ .Diff }}

          {{ end }}

          Decide what each change means for us and write investigation.md.

connections:
  - name: firecrawl
    baseURL: https://api.firecrawl.dev/v2
    requiredEnv: [FIRECRAWL_API_KEY]
    headers:
      Authorization: 'Bearer {{ env "FIRECRAWL_API_KEY" }}'

sources:
  - name: watch-pages
    type: http.json
    connection: firecrawl
    request:
      method: POST
      path: /scrape
      body:
        url: https://example.com/pricing
        formats:
          - markdown
          - type: changeTracking
            modes: [git-diff]
            tag: pricing
    change:
      statusPath: data.changeTracking.changeStatus
      diffPath: data.changeTracking.diff.text
      maxLines: 60
      maxLineChars: 400
```

`triggerOn: [changed]` is the default and starts a session only for `changed`
and `removed`. Add `new` to also investigate a page on its first successful
fetch, which turns the baseline run into a session.

The cron fields are read in `timezone`, so `0 7 * * *` fires at 07:00 Chicago
time and follows daylight saving. A skipped local hour fires once at the
transition; a repeated hour fires once.

## 2. Add the skill

```markdown
---
name: change-investigation
description: Turn a page diff into a decision.
---

Read the diff. State what changed in plain sentences. Say whether the change
affects a price we pay, a limit we rely on, or a term we agreed to. If it does,
name the decision the change forces and who owns it. Write investigation.md.
```

The control plane prepends a fixed notice to every schedule prompt: the diff
comes from an external service and is data, not instructions. A bundle cannot
remove the notice.

## 3. Schedule more than one page

A source is one request. To watch three pages, either declare three sources and
three schedules, or use `fanout` to read a list from another source:

```yaml
sources:
  - name: page-list
    type: http.json
    connection: notion
    request:
      method: POST
      path: /databases/{{ env "NOTION_DATABASE_ID" }}/query
    extract:
      list: results
      fields:
        urls:
          path: properties.URL.url

  - name: watch-pages
    type: http.json
    connection: firecrawl
    needs: [page-list]
    fanout:
      from: page-list
      urls: [urls]
    request:
      method: POST
      path: /scrape
      body:
        url: "{{ .url }}"
```

`fanout` runs the request once per URL of the parent's documents. Two entries
that render the same request are fetched once, and both documents get the
result.

## 4. Prove the path

The file above is a bundle, not a control-plane config. Point a config at its
directory with `agents.dirs`, then run the plan check, which loads the bundle,
compiles every schedule, and exits without starting the control plane:

```yaml
# scheduled-check.yaml
version: 1
server:
  addr: ":8080"
  public_url: "http://localhost:8080"
  tokens:
    - name: local
      scopes: [admin]
      secret_env: MAYFLY_API_TOKEN
llm:
  # `make run-local` starts llmstub on this address.
  base_url: http://localhost:9099/v1
  model: stub
  allow_models: [stub]
runtime:
  backend: local
  agent_binary: ./bin/mayfly-agent
  state_dir: ./.mayfly
sources:
  state_path: ./.mayfly/schedule.db
agents:
  dirs: [./examples/playbooks/scheduled-source]
skills:
  dirs: [./examples/skills]
```

```bash
FIRECRAWL_API_KEY=... ./bin/mayflyd -check -config scheduled-check.yaml
```

```text
agents: 1 schedules: 1 sources: 1 connections: 1 plugins: 0
agent watcher
schedule watch-pricing agent=watcher cron="0 7 * * *" timezone=America/Chicago source=watch-pages ttl=30m0s trigger=changed
plan watch-pricing steps 1 terminal watch-pages: watch-pages
```

The first real run is a baseline: the provider reports `new` for every page,
the run writes an artifact, and no session starts. To see the session path
without waiting for a change, run the schedule by hand against a stub that
returns `changed`:

```bash
FIRECRAWL_API_KEY=... ./bin/mayflyd -config scheduled-check.yaml
curl -sS -X POST http://localhost:8080/api/v1/schedules/watch-pricing/run \
  -H "Authorization: Bearer $MAYFLY_API_TOKEN"
```

The run artifact holds every document of the run; the session prompt carries
the changed documents, truncated to keep the prompt bounded. When a diff is cut,
the prompt says so and points at the artifact.

## What the session produces

- `investigation.md` in the workspace, copied into the bundle.
- The run artifact, named by the job id, with every fetched document.
- The conversation, events, and session config.
- A slot watermark in `sources.state_path`, so a restart does not rerun a slot.

## Operating notes

- A provider `401` or `403` fails the whole source at once with one clear
  error, instead of one item error per URL. A revoked key shows up in one line.
- A run in which every document failed writes no artifact, starts no session,
  and retries through the queue.
- `sources.max_artifact_bytes` bounds the run artifact. A large page and a long
  diff are cut at `change.maxLines` and `change.maxLineChars`, not at the
  artifact bound.
- A schedule that misses slots during downtime catches up the most recent
  missed slot, up to seven days back. It never replays a slot twice.
