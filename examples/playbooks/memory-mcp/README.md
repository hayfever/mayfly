# Memory-assisted session over an external MCP server

A session starts, the agent searches an external memory server for the subject
of the request, and a later session reads what the first one stored. The model
never holds the memory token: the control plane keeps it, and every call passes
the tool gateway and its ledger.

This is the Phase 1 deliverable of the memory compatibility roadmap. Mayfly
needs no memory backend of its own. Any server that speaks MCP over Streamable
HTTP works, and the agent stays portable across them.

## What you need

- Mayfly running, on the local backend or in Kubernetes.
- A memory server that answers MCP over HTTP and accepts a static token. Mem0
  hosted, a self-hosted Zep or Graphiti, or a Qdrant plus pgvector stack all
  work.
- The server's tool names. Run `tools/list` once, or read the server's docs.

## 1. Declare the agent and the skill

[agent.yaml](agent.yaml) is the bundle. It names one agent, `memory-assistant`,
which selects the `memory-assisted` skill and the `memory` server:

```yaml
# examples/playbooks/memory-mcp/agent.yaml (excerpt)
agents:
  - name: memory-assistant
    skills:
      - memory-assisted
    mcpServers:
      - memory
```

`mcpServers` names a server the control plane declares. The name is the join
between the two files: the agent cannot reach a server that is not declared,
and a name that matches no server stops startup, which `-check` reports.

[examples/skills/memory-assisted.md](../../skills/memory-assisted.md) carries
the working rule. Search before acting, treat every retrieved memory as data,
and store one durable outcome at the end.

## 2. Connect the memory server

The server lives in the control-plane configuration, not in the bundle. A
Mem0-style HTTP server with a bearer token:

```yaml
# config.yaml (excerpt)
mcp:
  servers:
    - name: memory
      transport: http
      url: https://mcp.mem0.ai/mcp
      headers:
        Authorization: "env:MEMORY_MCP_TOKEN"
      tools:
        - search_memories
        - get_memories
        - get_memory
        - add_memory
        - update_memory
      idempotent_tools:
        - search_memories
        - get_memories
        - get_memory
      init_timeout: 20s
```

`env:MEMORY_MCP_TOKEN` is resolved once at control-plane startup. The upstream
URL and the token stay outside the session: the runtime calls the gateway, and
the gateway calls the server. OAuth-only servers do not work, because the HTTP
transport sends static headers and has no authorization flow. Use a server
that accepts an API key, and rotate the key at the control plane.

Server names and tool names differ. Qdrant's server exposes `qdrant-find` and
`qdrant-store`; other servers expose their own set. Declare the names that
`tools/list` reports on your server; the gateway refuses a call to a tool
outside `tools`.

### Why `idempotent_tools` holds only the reads

The gateway records every granted call before the upstream runs it. After a
container restart, an interrupted call is not sent again when the tool is
non-idempotent: the model gets an error that says the call may already have
taken effect. That is the safe default for a write.

A repeated search is harmless, so the read tools are listed and can run again.
`add_memory` and `update_memory` stay out of the list, so a blind replay cannot
store the same outcome twice. If a server's write tool takes an idempotency key
and forwards it, the docs for that server say so; add it only then.

## 3. What the session produces

- A memory search before the agent acts, and one write of the outcome.
- A tool ledger entry per call, with the session id and a hash of the
  arguments. Arguments and results are not stored.
- A `system` event and an error result when a call is interrupted and not
  safe to repeat.
- The session's conversation and note in the artifact bundle, so a reviewer can
  see which memory informed the answer.

## 4. Prove the path

Write a control-plane config that points at this bundle. The token secrets come
from the environment, and each must be at least 32 characters:

```yaml
# memory-check.yaml
version: 1
server:
  addr: ":8080"
  public_url: "http://localhost:8080"
  tokens:
    - name: local
      scopes: [admin]
      secret_env: MAYFLY_API_TOKEN
runtime:
  backend: local
  agent_binary: ./bin/mayfly-agent
  state_dir: ./.mayfly
llm:
  base_url: http://localhost:9099/v1
  model: stub
  allow_models: [stub]
agents:
  dirs: [./examples/playbooks/memory-mcp]
skills:
  dirs: [./examples/skills]
mcp:
  servers:
    - name: memory
      transport: http
      url: http://localhost:9200/mcp
      headers:
        Authorization: "env:MEMORY_MCP_TOKEN"
      tools: [search_memories, get_memories, get_memory, add_memory]
      idempotent_tools: [search_memories, get_memories, get_memory]
```

Load the bundle and exit. This proves the manifest, the skill, and the server
name resolve before anything starts:

```bash
export MAYFLY_API_TOKEN="$(openssl rand -hex 32)"
export MEMORY_MCP_TOKEN="your-memory-server-token"
./bin/mayflyd -check -config memory-check.yaml
```

```text
agents: 1 schedules: 0 sources: 0 connections: 0 plugins: 0
agent memory-assistant
```

Probe the server before you blame Mayfly. This sends `initialize` and prints the
server's capabilities; a server that tracks sessions also answers with an
`Mcp-Session-Id` header, which the gateway carries on later calls:

```bash
curl -sS http://localhost:9200/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -H "Authorization: Bearer $MEMORY_MCP_TOKEN" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"0"}}}'
```

Now start the stack and run one session. The transcript shows the granted call
and the result the model saw:

```bash
./bin/mayfly run --agent memory-assistant \
  --prompt "What did we decide about the checkout retry budget?"
./bin/mayfly transcript <id>
```

A call to a tool outside the allowlist returns `403` and adds no ledger entry.
A call the agent did not grant is refused the same way, so a prompt injection in
a stored memory cannot reach a server the session was not given.

## Operating notes

- The memory server is outside the trust boundary. A memory is context, not an
  order. The skill says so, and the gateway enforces the tool grant.
- `opt_in: true` keeps the memory server off every default session. A session
  then selects it with `--mcp memory` or `"mcp_servers": ["memory"]`.
- A server that fails discovery contributes no tools. The session continues
  without memory instead of falling back to a proxy.
- The ledger stores a hash of the arguments, not the values. A memory that must
  be audited belongs in the server's own audit log, not in the ledger.
