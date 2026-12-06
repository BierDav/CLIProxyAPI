# MCP gateway

The proxy can serve one MCP endpoint, `/mcp`, that aggregates the tools of
several upstream MCP servers. Agents configure a single MCP server (the proxy)
with their usual client API key and see the tools of every upstream they may use.

This is a fork patch (`mcp-gateway` in `.fork-kit.toml`). The code lives in
`internal/mcpgateway`; the server hooks are in `internal/api/server_mcp_gateway.go`.

## Endpoint

- URL: `https://<proxy>/mcp`, MCP Streamable HTTP transport.
- Authentication: the same client API keys as `/v1` (`Authorization: Bearer <key>`,
  `X-Api-Key`, and the other forms the access providers accept). Requests without
  a valid key get `401`. The endpoint requires a key even if the proxy has no
  `api-keys` configured; it then rejects every request.
- When `mcp-gateway.enabled` is false, `/mcp` answers `404`.
- While the proxy is in example-API-key safe mode, `/mcp` answers `403` like
  `/v1`.
- The SDK's DNS-rebinding check (reject loopback connections with a non-local
  `Host`) is off, because an ingress or sidecar that connects over loopback
  with the public `Host` would fail it. Validate the public `Host` and `Origin`
  at the ingress.

The endpoint is **stateless**: it never issues an `Mcp-Session-Id`, and every
POST is answered on its own. Any replica can serve any request, so it needs no
session affinity behind a load balancer. `GET` and `DELETE` answer `405`, which
the specification allows; clients then use POST only. Responses to POST are SSE
streams with a comment line every 30 seconds, so a slow tool call is not cut off
by an idle timeout in an ingress.

Supported protocol versions are those of the Go SDK (`2025-03-26` through
`2026-07-28`).

Example client configuration (Claude Code):

```json
{
  "mcpServers": {
    "gateway": {
      "type": "http",
      "url": "https://proxy.example.com/mcp",
      "headers": { "Authorization": "Bearer ${CLIPROXY_API_KEY}" }
    }
  }
}
```

## Configuration

```yaml
mcp-gateway:
  enabled: true
  tool-cache-ttl: "5m"
  upstreams:
    - name: "docs"
      transport: "streamable-http"
      url: "https://mcp.example.com/mcp"
      headers:
        Authorization: "Bearer ${DOCS_MCP_TOKEN}"
      exclude-tools: ["delete_page"]
      timeout: "60s"
    - name: "local"
      transport: "stdio"
      command: "/usr/local/bin/some-mcp-server"
      args: ["--read-only"]
      env:
        SOME_TOKEN: "${SOME_MCP_TOKEN}"
  keys:
    - api-key: "your-api-key-1"
      upstreams: ["docs"]
```

| Field | Meaning |
| --- | --- |
| `enabled` | Serve `/mcp`. |
| `tool-cache-ttl` | How long an upstream's tool list is cached (Go duration, default `5m`). |
| `upstreams[].name` | Tool prefix. 1-32 letters, digits or `-` (no `_`), unique ignoring case. |
| `upstreams[].disabled` | Keep the entry without serving it. |
| `upstreams[].transport` | `streamable-http` (default), `sse` (the older HTTP+SSE transport) or `stdio`. |
| `upstreams[].url` | Endpoint for `streamable-http` and `sse`. |
| `upstreams[].headers` | Sent with every HTTP request to the upstream. |
| `upstreams[].command`, `args`, `env` | Process for `stdio`. It inherits the proxy's environment plus `env`. |
| `upstreams[].include-tools` | If set, only these upstream tools are exposed. |
| `upstreams[].exclude-tools` | Upstream tools to hide. |
| `upstreams[].timeout` | Limit for one tool call (Go duration). Empty means no limit. |
| `upstreams[].inference-egress` | Mark direct HTTP dials to this upstream as inference traffic for the HA drain fence. Default `false`. |
| `keys[].api-key`, `keys[].upstreams` | Restrict a client key to these upstreams. A key without an entry sees every upstream; an entry with an empty list sees none. |

Values in `url`, `headers` and `env` may reference environment variables as
`${NAME}`; a bare `$` is kept literally. Keep upstream tokens in the environment
(for example a Kubernetes Secret) rather than in `config.yaml`. The proxy has no
other secret store for these values.

An invalid upstream entry is logged and skipped; the other upstreams keep
working. Changes to the section are applied by the normal config hot reload:
added upstreams appear on the next `tools/list`, removed ones are disconnected
(their stdio process is stopped), and an upstream whose connection settings
are unchanged keeps its session even if its filters or timeout change.

## Tools

Each upstream tool is exposed as `<upstream>__<tool>`, for example
`docs__search`. Exposed names use only `[A-Za-z0-9_-]` and are at most 64
characters, which satisfies MCP and the OpenAI and Anthropic function name rules.
A tool name that contains other characters, or would make the name too long, is
cleaned and gets an 8-character hash suffix (`docs__search_pages_1a2b3c4d`), so
distinct tools never share a name. Descriptions, schemas and annotations are
passed through unchanged.

- `tools/list` merges the cached lists of the upstreams the key may use and
  answers at once. A stale list (after the TTL, a
  `notifications/tools/list_changed` or a reconnect) is refreshed in the
  background, at most four upstreams at a time. Only an upstream's very first
  discovery waits, bounded by the 15-second connect timeout, so a hung upstream
  cannot hold the aggregate.
- `include-tools` and `exclude-tools` apply to every list and call, including
  cached lists, so a filter change takes effect immediately.
- `tools/call` is routed by prefix to the upstream with the original tool name.
  Calling a tool of an upstream the key may not use, or one that does not exist,
  is a JSON-RPC `invalid params` error ("unknown tool"), the same as for a tool
  that does not exist.
- Upstreams connect lazily on first use and reconnect on the next use after
  their session ends. If an upstream is down, the others keep working: its last
  known tools stay listed, and calling one returns a tool result with
  `isError: true` and a message naming the upstream. Background refreshes retry
  a failed upstream at most every 5 seconds; calls always try to connect.
- HTTP upstreams only talk to the configured origin (scheme, host and port).
  A legacy SSE `endpoint` event or a redirect that points elsewhere is refused
  before any request is sent, so configured headers never leave the origin.
- Progress notifications, sampling and elicitation are not relayed. Prompts and
  resources are not aggregated.

## Access policy and reloads

A reload publishes the new client API keys and the new MCP allowlist in two
steps. To avoid a window in which a newly added restricted key sees every
upstream, the gateway only treats a config API key as unrestricted if that key
belongs to the same configuration as the allowlist; any other config key is
denied until the gateway catches up. Principals from other access providers
are not config keys and follow the allowlist only. Each request uses one
configuration for both `tools/list` and `tools/call`.

## Logging

Every tool call is logged at info level:

```
msg="mcp tool call" component=mcp-gateway key_id=sha256:2c70e12b7a06 upstream=docs tool=docs__search duration_ms=184 outcome=ok
```

`key_id` is the first 12 hex digits of the key's SHA-256, never the key.
Error text in logs, status and tool results is redacted: configured header and
env values, URL userinfo, query strings and fragments are removed, and upstream
error messages are shortened to 300 characters.
`outcome` is one of `ok`, `tool_error` (the upstream reported an error),
`upstream_error`, `timeout`, `canceled` or `unknown_tool`. A stdio upstream's
stderr is logged at debug level.

## Status

`GET /v0/management/mcp-gateway/status` (management key required) returns:

```json
{
  "enabled": true,
  "tool_cache_ttl": "5m0s",
  "upstreams": [
    {
      "name": "docs",
      "transport": "streamable-http",
      "state": "connected",
      "tool_count": 12,
      "tools_fetched_at": "2026-12-06T10:00:00Z",
      "last_connected_at": "2026-12-06T10:00:00Z"
    }
  ]
}
```

`state` is `idle` (not used yet), `connected`, `disconnected` (the session ended;
the next use reconnects), `error` (the last connection attempt failed; see
`last_error`) or `closed`. The status is per replica.

## High availability

- No state is shared between replicas. Each replica keeps its own upstream
  sessions and tool cache, and a client may hit a different replica on every
  request.
- On shutdown the HTTP server first drains in-flight requests (within
  `shutdown-timeout`), then the gateway closes its upstream sessions and stops
  stdio processes, including upstreams that an earlier reload removed.
- Removing or reconnecting an upstream cancels its handshakes and calls in
  flight and closes idle HTTP connections. A stdio process that has not exited
  2 seconds after its session was closed is killed and reaped, so a wedged
  server that stops reading cannot block a reload or shutdown.
- MCP traffic is not inference traffic. Only an upstream with
  `inference-egress: true` has its direct HTTP dials marked
  (`helps.WithInferenceDial`); with `CLIPROXY_HA_INFERENCE_EGRESS=1` the drain
  fence then lets in-flight tool calls on a draining replica connect.

## Deadlines (exception to the AGENTS.md timeout rule)

AGENTS.md forbids timeouts once an upstream connection is established. The
gateway deliberately keeps these, because one shared endpoint aggregates many
independent servers:

- connect, initialize and refreshing a tool list: 15 seconds, so a hung
  upstream cannot hold `tools/list` or the connection pool;
- closing a removed upstream: 2 seconds, then the stdio process is killed;
- a tool call: only `upstreams[].timeout`, which is off by default.
- A stdio upstream runs once per replica.

## Limits and follow-ups

- No OAuth to upstreams; use static headers.
- No management panel UI; the status endpoint is JSON only.
- No relay of progress notifications, prompts or resources.
- Allowlists match the key value; there is no per-key name.
