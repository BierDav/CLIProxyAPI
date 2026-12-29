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
- Header credentials shorter than 4 characters are refused at configuration
  time, because they cannot be redacted from error text without mangling it.
- When `mcp-gateway.enabled` is false, `/mcp` answers `404`.
- While the proxy is in example-API-key safe mode, `/mcp` answers `403` like
  `/v1`.
- The SDK's DNS-rebinding check (reject loopback connections with a non-local
  `Host`) is off, because an ingress or sidecar that connects over loopback
  with the public `Host` would fail it. Validate the public `Host` and `Origin`
  at the ingress.

### Protocol: stateless Streamable HTTP

`/mcp` runs the Streamable HTTP transport in **stateless** mode, so any replica
can serve any request without session affinity and the gateway keeps no
per-client state. It accepts both the stateless MCP revision **2026-07-28**
(`server/discover` and per-request `_meta.io.modelcontextprotocol/*`) and
earlier Streamable HTTP revisions (**2025-11-25**, **2025-06-18**,
**2025-03-26**) via stateless `initialize` handshakes so clients that have not
adopted 2026-07-28 yet (such as Codex) can connect.

Responses to POST are SSE streams scoped to the request, with an SSE comment
every 30 seconds so a slow tool call is not cut off by an ingress idle timeout,
and `X-Accel-Buffering: no` so reverse proxies do not buffer them.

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
  public-url: "https://proxy.example.com"
```

| Field | Meaning |
| --- | --- |
| `enabled` | Serve `/mcp`. |
| `tool-cache-ttl` | How long an upstream's tool list is cached (Go duration, default `5m`). |
| `upstreams[].name` | Tool prefix. 1-32 letters, digits or `-` (no `_`), unique ignoring case. |
| `upstreams[].disabled` | Keep the entry without serving it. |
| `upstreams[].transport` | `streamable-http` (default), `sse` (the deprecated 2024-11-05 HTTP+SSE transport) or `stdio`. |
| `upstreams[].url` | Endpoint for `streamable-http` and `sse`. |
| `upstreams[].headers` | Sent with every HTTP request to the upstream. |
| `upstreams[].command`, `args`, `env` | Process for `stdio`. It inherits the proxy's environment plus `env`. |
| `upstreams[].include-tools` | If set, only these upstream tools are exposed. |
| `upstreams[].exclude-tools` | Upstream tools to hide. |
| `upstreams[].timeout` | Limit for one tool call (Go duration). Empty means no limit. |
| `upstreams[].inference-egress` | Mark direct HTTP dials to this upstream as inference traffic for the HA drain fence. Default `false`. |
| `keys[].api-key`, `keys[].upstreams` | Restrict a client key to these upstreams. A key without an entry sees every upstream; an entry with an empty list sees none. |
| `public-url` | External base URL of the proxy, used for upload and download URLs. Empty uses the request's origin (honoring `X-Forwarded-Proto` and `X-Forwarded-Host`). The old location `connectors.public-url` still works but is deprecated. |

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
- A tool call is never retried.
- If the client's `tools/call` carries a progress token, the upstream's progress
  for that call is relayed in the call's response stream under the client's
  token. For HTTP upstreams progress is read from the upstream's response stream
  in order, so none is lost; for stdio upstreams it is best effort (the SDK
  dispatches notifications asynchronously, so one that arrives just before the
  result can be dropped).
- Prompts, resources and resource subscriptions are not offered downstream.

### File uploads (`gateway__upload_file`)

Tools that take a file take its content as base64 inside the tool call (for
example `matrix__send_file_bytes`'s `body_base64`). A model cannot write out a
real file that way: 545 KB of PDF is about 727 KB of base64, roughly 180 000
tokens. And `/mcp` takes at most 4 MiB per request (the Go MCP SDK's limit).
The gateway therefore offers its own tool, `gateway__upload_file`, listed for
every key that may use at least one upstream:

1. `gateway__upload_file` returns a one-time `upload_url`,
   `<public-url>/mcp/uploads/<token>` (the request's origin when `public-url`
   is unset), and the command to use it. The base URL must be a plain http(s)
   URL without shell-special characters, otherwise the tool asks to set
   `mcp-gateway.public-url`.
2. The agent sends the file from its shell:
   `curl --fail -sS --globoff --upload-file <path> '<upload_url>'` (PUT, or POST with
   the raw file as the body). No API key is needed: the 256-bit token is the
   credential, works once and expires after an hour. The answer is
   `201 {"ref": "cliproxy-upload:…", "size", "sha256", "expires_at"}`.
3. The agent passes the ref wherever a tool expects base64 file content, at any
   depth of the arguments (`{"body_base64": "cliproxy-upload:…"}`,
   `{"files": [{"name": "a.pdf", "content_base64": "cliproxy-upload:…"}]}`).
   Before the call goes to the upstream, the gateway puts in the file's base64
   for every argument string that equals a ref. Text that only mentions a ref is
   left alone. An unknown or expired ref fails the call with a tool error. A ref
   works in any number of calls for an hour. Refs are expanded only for tools
   the key may call, and to at most 64 MiB of base64 per call.

Limits: 32 MiB per file and 128 MiB for all live uploads together, counted
before a body is read. Any request to a live upload URL uses it up, whatever
the outcome, so a failed upload needs a new URL and a logged upload path is
never usable. At most 256 upload URLs not used yet. The upstream's own limits still apply to the
expanded call: matrix-mcp reads requests without a size limit and accepts
attachments up to 10 MiB, while an HTTP upstream built on the Go MCP SDK keeps
its default 4 MiB per request (about 3 MiB of file) unless it raises
`MaxRequestBodyBytes`. Plugin servers have no request limit. The upstream
name `gateway` is reserved for these tools. Uploads live in the active
replica's memory, so a failover loses them and the agent uploads again.
Request logging skips `/mcp/uploads/`, so file content and upload tokens
never reach the request log. The `/mcp` calls carry only the ref.

### File downloads (plugin servers)

A plugin tool can hand the agent a file of any size without returning its
bytes. It names where the file is, and the gateway gives the agent a URL that
streams it. Nothing is stored or buffered whole.

1. The plugin puts the source in the result's `_meta` and writes
   `cliproxy-download-url` wherever the URL belongs in the content or
   `structuredContent`:
   `"_meta": {"cliproxy/download": {"url", "headers", "filename", "media_type"}}`.
   Only `url` (http or https) is required; `headers` go to the source with the
   request. One file per result.
2. The gateway removes that `_meta` entry, so the agent never sees the source
   or its credentials, and replaces the placeholder with
   `<public-url>/mcp/downloads/<token>`.
3. The agent fetches it from its shell, for example
   `curl --fail -sS --output book.pdf '<download_url>'`. No API key is needed:
   the 256-bit token is the credential and expires after an hour. The URL works
   more than once and passes `Range` on, so an interrupted download can resume.

If the source answers with an error, or with a web page or JSON where the
plugin announced another `media_type`, the URL answers `502` with the reason. A
source that fails halfway breaks the connection, so a partial file never looks
complete. At most 1024 links are live. They are in the active replica's
memory: after a failover the agent calls the tool again. The request and access
logs skip `/mcp/downloads/`; full request logging still records the `/mcp`
response that hands out the URL, like every other tool result. The plugin's
`headers`, except `User-Agent`, never follow a redirect to another origin. Only plugins can do this; the entry has no effect
in the result of a configured upstream.

### Discover tools on demand

Connect to `/mcp?tools=deferred` to list only the gateway helpers. Call
`gateway__discover` with no arguments for service names, with `service`
for that service's tool names, or with a full `name` for one schema.
Pass that `name` and an `arguments` object to `gateway__call`. The usual
key permissions, tool filters, upload references and call handling apply.
Clients using `/mcp` still receive the full tool list.

## Plugin servers

Plugins can serve MCP servers too (fork patch "plugin-mcp"). Each server a
plugin declares becomes an upstream of the same name, served in process: no
`upstreams` entry, process or URL is needed. Prefixing, `keys` allowlists,
tool caching and status work as for any other upstream. Configured upstreams
win a name conflict; the plugin server is then skipped with a
warning. The set follows the plugins: loading, reconfiguring or removing a
plugin updates the gateway, and a reloaded plugin gets a fresh upstream
session.

The capability exists only in ABI 1, as a fork-only extension of the plugin
contract:

- `plugin.register` / `plugin.reconfigure` results declare the servers in
  `capabilities.mcp_servers`, a list of `{"name", "title", "description"}`.
  Names follow the upstream rules (letters, digits and `-`, at most 32
  characters). The official host ignores the field.
- `mcp.tools.list` receives `{"server", "host_callback_id"}` and returns
  `{"tools": [<MCP Tool>, ...]}`. The gateway asks on every tool-list refresh,
  so a plugin can change its tools at any time.
- `mcp.tools.call` receives `{"server", "name", "arguments", "host_callback_id"}`
  and returns `{"result": <MCP CallToolResult>}`. Tool failures belong in the
  result with `isError`; an RPC error is shown to the client as a tool error
  naming the plugin.

`host_callback_id` lets the plugin make host callbacks (`host.http.do`,
`host.auth.*`, ...) while it serves the call. The plugin SDK in
[cliproxyapi-plugins](https://github.com/BierDav/cliproxyapi-plugins)
(`framework/mcpserver`) bridges these methods to an ordinary go-sdk
`mcp.Server`. The host side is `sdk/pluginapi/mcp.go`,
`internal/pluginhost/rpc_mcp.go` and `internal/mcpgateway/plugins.go`.

## Built-in connectors (removed)

Earlier versions had built-in connectors (Google through workspace-mcp,
mailboxes through mailbox-mcp, Matrix through a matrix-mcp deployment, Moodle
through Moodle-MCP, Google Home through ghome), an account-linking page in the
management panel and the in-process `hub` tools, with their servers bundled in
the Docker image. These integrations are now plugins in
[cliproxyapi-plugins](https://github.com/BierDav/cliproxyapi-plugins)
(`google`, `mail`, `matrix`, `moodle`, `googlehome`) that serve their tools as
[plugin servers](#plugin-servers) and keep their accounts as host credentials.

An existing `mcp-gateway.connectors` section still loads: it is ignored, with
one warning per load that the integrations moved to plugins, and it is kept
unchanged when the configuration is saved. Its accounts are not migrated;
link them again in the plugins, then delete the section. Its `public-url` is
still read when `mcp-gateway.public-url` is unset, with a deprecation warning.

## Upstream protocol revisions

Upstreams may speak either era. Per upstream the gateway first tries the
2026-07-28 `server/discover`, and falls back to the `initialize` handshake of
2025-03-26 through 2025-11-25 (including `Mcp-Session-Id` sessions). The
negotiated revision is shown as `protocol` in the status. Downstream clients
always speak 2026-07-28 to the gateway, whatever the upstream speaks.

## Legacy upstreams

An upstream that only speaks a session-based revision is adapted to the
stateless endpoint like this:

- **One shared session per replica.** Each replica keeps one initialized
  session per legacy upstream and multiplexes every downstream request over it.
  The session belongs to the gateway, never to a downstream client.
- **Session state is shared by all clients.** An upstream server that keeps
  per-session state (a selected project, a login, a working directory) shares
  it across every client of the gateway on that replica, and differs between
  replicas. Such servers are not suitable behind the gateway.
- **Expired sessions.** If the upstream forgets the session (HTTP 404 for the
  session), the gateway re-initializes. `tools/list` is idempotent and is
  retried once transparently. `tools/call` is never retried: the client gets a
  tool error saying the call did not run, and the next request uses a new
  session.
- **Notifications.** Progress for an in-flight call is relayed as above.
  `notifications/tools/list_changed` refreshes the tool cache. Other unsolicited
  notifications (for example log messages) are logged at debug level and
  otherwise dropped.
- **Server-to-client requests.** 2026-07-28 carries sampling, elicitation and
  roots only as `input_required` results (MRTR), which a legacy upstream's
  requests cannot be mapped to. The gateway does not advertise sampling or
  elicitation to upstreams and answers such requests with a JSON-RPC error at
  once; `roots/list` is answered with an empty list. Nothing waits on the
  downstream client.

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

`GET /v8/management/mcp-gateway/status` (management key required; the deprecated `/v0/management` path still works) returns:

```json
{
  "enabled": true,
  "tool_cache_ttl": "5m0s",
  "upstreams": [
    {
      "name": "docs",
      "transport": "streamable-http",
      "state": "connected",
      "protocol": "2026-07-28",
      "tool_count": 12,
      "tools_fetched_at": "2026-12-06T10:00:00Z",
      "last_connected_at": "2026-12-06T10:00:00Z"
    }
  ]
}
```

`state` is `idle` (not used yet), `connected`, `disconnected` (the session ended;
the next use reconnects), `error` (the last connection attempt failed; see
`last_error`) or `closed`. `protocol` is the revision negotiated with the
upstream (for example `2026-07-28`, or `2025-11-25` for a legacy upstream).
The status is per replica.

## High availability

- No state is shared between replicas. Each replica keeps its own upstream
  sessions and tool cache, and a client may hit a different replica on every
  request.
- On shutdown the HTTP server first drains in-flight requests (within
  `shutdown-timeout`), then the gateway closes its upstream sessions and stops
  stdio processes, including upstreams that an earlier reload removed.
- Removing or reconnecting an upstream cancels its handshakes and calls in
  flight and closes idle HTTP connections. A stdio child is tracked from the
  moment it starts, including while it is still initializing; one that has not
  exited 2 seconds after its retirement began is killed and reaped before
  shutdown completes, so a child that ignores SIGTERM or stops reading cannot
  block a reload or shutdown.
- A tool-list refresh that does not finish within the connect timeout drops the
  session and kills a stdio child, which releases I/O stuck on a server that
  stopped reading, and frees the refresh slot.
- MCP traffic is not inference traffic. Only an upstream with
  `inference-egress: true` has its direct HTTP dials marked
  (`helps.WithInferenceDial`); with `CLIPROXY_HA_INFERENCE_EGRESS=1` the drain
  fence then lets in-flight tool calls on a draining replica connect.

## Deadlines (exception to the AGENTS.md timeout rule)

AGENTS.md forbids timeouts once an upstream connection is established. The
gateway deliberately keeps these, because one shared endpoint aggregates many
independent servers:

- connect, discover or initialize, and refreshing a tool list: 15 seconds, so
  a hung upstream cannot hold `tools/list` or the refresh slots; a caller
  waiting on a first discovery gives up after 15 seconds plus the 2-second
  grace even if the upstream's I/O is stuck;
- closing a removed upstream: 2 seconds, then the stdio process is killed;
- a tool call: only `upstreams[].timeout`, which is off by default.

A stdio upstream runs once per replica.

## Limits and follow-ups

- No OAuth to hand-configured upstreams; use static headers. Plugin servers
  manage their own accounts.
- No prompts, resources or resource subscriptions downstream.
- No relay of upstream server-to-client requests (sampling, elicitation) as
  2026-07-28 `input_required` results.
- stdio progress relay is best effort.
- Allowlists match the key value; there is no per-key name.
