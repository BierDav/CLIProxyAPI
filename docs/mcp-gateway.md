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
example `matrix__send_file_bytes`'s `body_base64` or
`hub__moodle_submit_files`'s `content_base64`). A model cannot write out a
real file that way: 545 KB of PDF is about 727 KB of base64, roughly 180 000
tokens. And `/mcp` takes at most 4 MiB per request (the Go MCP SDK's limit).
The gateway therefore offers its own tool, `gateway__upload_file`, listed for
every key that may use at least one upstream:

1. `gateway__upload_file` returns a one-time `upload_url`,
   `<public-url>/mcp/uploads/<token>` (the request's origin when `public-url`
   is unset), and the command to use it. The base URL must be a plain http(s)
   URL without shell-special characters, otherwise the tool asks to set
   `connectors.public-url`.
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
`MaxRequestBodyBytes`. The in-process `hub` has no request limit. The upstream
name `gateway` is reserved for these tools. Uploads live in the active
replica's memory, so a failover loses them and the agent uploads again.
Request logging skips `/mcp/uploads/`, so file content and upload tokens
never reach the request log. The `/mcp` calls carry only the ref.

## Plugin servers

Plugins can serve MCP servers too (fork patch "plugin-mcp"). Each server a
plugin declares becomes an upstream of the same name, served in process: no
`upstreams` entry, process or URL is needed. Prefixing, `keys` allowlists,
tool caching and status work as for any other upstream. Configured upstreams
and connectors win a name conflict; the plugin server is then skipped with a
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

## Connectors and the gateway page

Besides hand-configured `upstreams`, the gateway has built-in connectors. Each
one runs a pinned MCP server (bundled in the Docker image) and feeds it the
credentials of an account linked on the gateway page:

| Connector | Upstream (tool prefix) | Server | Account |
| --- | --- | --- | --- |
| `google` | `google` | [workspace-mcp](https://github.com/taylorwilsdon/google_workspace_mcp) 2.6.0 (`--single-user --tools gmail calendar contacts`) | One Google account, linked with OAuth |
| `mailbox` | `mail` | [mailbox-mcp](https://github.com/jgalea/mailbox-mcp) 0.13.1 | Any number of IMAP and JMAP mailboxes |
| `matrix` | `matrix` | A [matrix-mcp](https://github.com/jlxq0/matrix-mcp) deployment (streamable HTTP) | One Matrix login on matrix-mcp's device |
| `moodle` | `moodle` | [Moodle-MCP](https://github.com/Faixiang/Moodle-MCP) 1.4.0 | One Moodle site, mobile web service token |
| (any of google, mailbox, moodle linked) | `hub` | The gateway itself, in process | The same accounts; see [Gateway tools](#gateway-tools-hub) |

### The page

The page is part of the management panel: **MCP gateway** in the panel's
navigation (`/management.html#/mcp-gateway`), from the fork's panel
(BierDav/Cli-Proxy-API-Management-Center, which this fork downloads by default).
It uses the panel's login and calls the linking API under
`/v8/management/mcp-gateway` (management key required). The old standalone
page `/mcp-gateway.html` redirects there. Both need the panel to be served
(not with `disable-control-panel` or Home) and to be the fork's panel.

| Path | Method | Purpose |
| --- | --- | --- |
| `/status` | GET | The status shown at `/v0/management/mcp-gateway/status`. |
| `/connectors` | GET | Connectors, linked accounts (without secrets) and upstream status; `?tools=1` adds the exposed tool names. |
| `/connectors/{kind}` | PATCH | `disabled`, and per kind `client_id`/`client_secret` (google) or `url`/`homeserver` (matrix). `enabled` and `public_url` set the gateway-wide fields. |
| `/connectors/{kind}` | DELETE | Unlink the account (mailbox: all accounts). |
| `/connectors/{kind}/test` | POST | Call a harmless tool and return its result. |
| `/connectors/google/link` | POST | Start the Google OAuth flow; returns the URL to open. |
| `/connectors/matrix/link` | POST | Start the Matrix SSO login; returns the URL to open. |
| `/connectors/moodle/link` | POST | `{site}`: returns the sign-in mode, and for SSO sites the mobile launch URL. |
| `/connectors/moodle/token` | POST | `{site, state, callback_url}`, `{site, token}` or `{site, username, password}`. |
| `/connectors/mailbox/accounts/{alias}` | PUT, DELETE | Add, change or remove a mailbox. An empty password keeps the stored one. |

OAuth and SSO redirects come back to `/mcp-gateway/callback`, which needs no
management key: a state that expires after 15 minutes authenticates it. The
state carries the pending link sealed with AES-GCM under a key derived from the
management secret (`MANAGEMENT_PASSWORD`, or else the configured key hash), so
the callback can reach any replica. Each replica accepts a state once. Redirect
URIs use `connectors.public-url`, or the origin of the
request that started the link. After a successful link the callback sends the
browser back to `/management.html#/mcp-gateway?linked=<kind>`.

Linked accounts are written into the `mcp-gateway.connectors` section of the
configuration through the normal management save, so they persist in the
configured store and every replica applies them on reload, like provider keys
elsewhere in the file. A changed account reconnects only its own upstream.

### Google

Create a Google OAuth client of type "Web application" with the redirect URI
`<public-url>/mcp-gateway/callback`, enable the Gmail, Calendar and People APIs,
and put the client ID and secret into `connectors.google` (directly, as
`${ENV}` references, or on the page). While the consent screen's publishing
status is "Testing", Google expires refresh tokens after 7 days; set it to "In
production" (unverified is fine for your own account). Linking requests
offline access to Gmail, Calendar and Contacts and stores the refresh token.
The gateway writes workspace-mcp's credential file into the state directory
before each start; workspace-mcp refreshes access tokens itself.
`start_google_auth` is hidden.

workspace-mcp's single-user mode still lists `user_google_email` as a required
argument of every tool. The gateway removes it from the exposed input schemas
and sets it to the linked account's address on every call, overriding any
value the client sends, so clients never ask for it.

### Mailboxes

Each account has an alias (letters, digits, `_`, `-`; it names the account in
mailbox-mcp's tools), `provider` `imap` or `jmap`, email, host and password,
plus IMAP `port` (993), `smtp-host` and `smtp-port` (587), or a JMAP
`session-url` (default `https://<host>/.well-known/jmap`). `read-only`,
`drafts-only`, `allowed-recipients` and `daily-send-limit` are mailbox-mcp's
guards. The gateway writes mailbox-mcp's `accounts.json` and its encrypted
`credentials.json` files (PBKDF2-SHA256 and AES-256-GCM under a random
passphrase per process) before each start. mailbox-mcp's out-of-band approval
queue needs a terminal and is not offered. `authenticate`, `reauth` and
`remove_account` are hidden.

### Matrix

matrix-mcp runs as its own service with a persistent crypto store (see its
documentation). Set `connectors.matrix.url` to its `/mcp` endpoint and
`homeserver` to the client API base URL. Linking:

1. reads the device id matrix-mcp advertises in its protected resource
   metadata (`urn:matrix:org.matrix.msc2967.client:device:<id>`);
2. sends the browser through the homeserver's SSO login
   (`/_matrix/client/v3/login/sso/redirect`), which with Matrix Authentication
   Service is a compatibility login;
3. exchanges the login token at `/_matrix/client/v3/login` for an access
   token bound to that device id, and stores it. The gateway sends it as
   `Authorization: Bearer` to matrix-mcp, which introspects it at MAS.
   Linking again logs the previous session out first.

For encrypted rooms, the device must be cross-signed. Press **Test** on the
page once (the first real tool call registers the device's keys), then open
matrix-mcp's `/setup`, sign in and paste the recovery key, then **Test** again.

### Moodle

Enter the site. For sites that sign in through SSO (`typeoflogin` 2 or 3,
for example FH OÖ's OIDC login) the page opens Moodle's mobile launch URL; after
signing in, Moodle shows a page whose "launch the app" link points to
`moodlemobile://token=…` (the launch URL sets `confirmed=1`; without it Moodle
redirects to that address, which desktop browsers drop silently), and that link
address is pasted back. The gateway checks its signature
(`md5(wwwroot + passport)`) and keeps the web service token. Sites with
password login accept username and password instead (the password is not
stored), and any site accepts a pasted token. Moodle-MCP's file tools return
download URLs that carry the token and are hidden, along with its setup tools.

### Running the connector servers

The image contains `workspace-mcp`, `mailbox-mcp`, `moodle-mcp` and `ghome` on the
`PATH`; `command`, `args`, `env`, `include-tools`, `exclude-tools` and
`timeout` under a connector override the defaults, and `name` renames its
upstream. Generated files live under `connectors.state-dir` (default: a
directory in the system temp directory), mode 0600, and are rewritten from the
configuration, so the directory needs no persistence. Each replica runs its own
copy of every stdio server. `disabled: true` keeps an account without serving it.

### Google Home (ghome)

Google's own Home MCP server (`https://home.googleapis.com/mcp`) needs a
Google Home Premium Advanced subscription. Without one, the image bundles
[ghome](https://github.com/piekstra/google-home-cli) 0.10.0 (MIT), which speaks
to the Google Home app's private API. It is not a connector: configure it as a
`stdio` upstream. Its tools are `ghome_devices`, `ghome_device_state`,
`ghome_device_set` (one light, plug or switch: power, brightness, color,
color temperature) and `ghome_room_lights` (a room's lights). Thermostats,
locks, speakers and routines are not offered. Google can change or close the
private API at any time.

```yaml
mcp-gateway:
  upstreams:
    - name: "googlehome"
      transport: "stdio"
      command: "ghome"
      args: ["mcp"]
      timeout: "60s"
      env:
        GHOME_MASTER_TOKEN: "${GHOME_MASTER_TOKEN}"
        GHOME_USERNAME: "${GHOME_USERNAME}"
        GHOME_ANDROID_ID: "${GHOME_ANDROID_ID}"
```

The image's ghome is patched (`internal/mcpgateway/ghome/gateway.patch`):

- It takes its credential from the environment instead of the OS keychain,
  which a container doesn't have: `GHOME_MASTER_TOKEN` (an `aas_et/…` gpsoauth
  master token), `GHOME_USERNAME` (the Google account) and `GHOME_ANDROID_ID`
  (the device id the token was minted for). It mints the hour-long bearer from
  the master token itself and keeps it in memory.
- The server keeps the home graph it read for 30 minutes. Every call needs it
  to find devices and rooms by name, and reading it takes most of a second: a
  read after the first takes about 0.2 s instead of 1 s. A device renamed or
  added in Google Home reaches the tools within that time.
- After a change it reads the state back first after 0.7 s, then at 1.5 s
  (where it used to look first) and 4.5 s, so a change Google shows quickly is
  confirmed sooner.

To get the three values, on a computer with a keychain: `ghome config set
username <account>`, then `ghome auth login` and paste the `oauth_token`
cookie from a sign-in at `https://accounts.google.com/EmbeddedSetup`. The
master token is the `master` field of the keychain item `piekstra.ghome` /
`<account>`, and `android_id` is in ghome's `config.json` (`ghome config
path`). A master token acts as the whole Google account and does not expire
until the account's password changes or the device is removed at
myaccount.google.com. Keep it in a Secret that the proxy gets as an
environment variable, never in `config.yaml`.

## Gateway tools (hub)

The gateway serves its own MCP tools as the upstream `hub`, in process (an
in-memory transport), so clients see them as `hub__<tool>`. They give machine
clients (for example the Prism worker) stable, structured contracts over the
accounts linked on the gateway page: mail change events, Google contacts and
Moodle assignments.

The code lives in `internal/mcpgateway/hub`. `hub.NewServer(accounts, opts)`
builds the server from a credential snapshot (`hub.Accounts`: the Google
account with its OAuth client, the `mailbox` connector accounts and the
Moodle account).

### Common behaviour

- Every tool returns its result as `structuredContent` (JSON, described by the
  tool's `outputSchema`) plus a one-line text summary in `content`. The
  summary holds counts only, never mail or contact text.
- Errors are tool results with `isError: true` and a short message. Input
  outside the documented bounds is an error, not clamped.
- Subjects, names, snippets, contact fields and assignment names are
  untrusted data. Mail text is cleaned before it is returned: valid UTF-8, no
  control characters, white space collapsed, length capped.
- Credentials never appear in logs, errors or results. The Moodle token is
  sent in the POST body, not the URL.

#### Deadlines (exception to the AGENTS.md timeout rule)

Hub clients sit behind a credential proxy that gives up after 20 seconds and
accepts at most 2 MB per response. So, deliberately:

- every tool call is bounded to 14 seconds (`Options.ToolTimeout`), and every
  outbound request runs under the request context narrowed to that budget;
- in `mail_changes` each account gets the budget minus 1.5 seconds, so a slow
  account becomes an `error` entry instead of failing the call;
- one `mail_changes` answer carries at most about 1 MiB of messages, one
  `contacts_list` page at most 1.5 MiB (a larger page is an error asking for a
  smaller `page_size`).

### mail_changes

New-mail events for every linked mailbox: the Google account (Gmail API) and
each `mailbox` connector account (`imap` or `jmap`). Only new arrivals in the
inbox are reported: Gmail label `INBOX`, the JMAP mailbox with role `inbox`,
the IMAP `INBOX`.

Input:

| Field | Meaning |
| --- | --- |
| `cursor` | Opaque cursor from the previous call. Omit it to baseline. |
| `max_messages` | 1-200, default 50, across all accounts. |

Output:

```json
{
  "cursor": "eyJ2IjoxLCJhY2NvdW50cyI6ey4uLn19",
  "has_more": false,
  "messages": [
    {
      "account": "gmail:me@example.com",
      "id": "18c2f0a9b1d2e3f4",
      "message_id": "<abc@example.com>",
      "thread_id": "18c2f0a9b1d2e3f4",
      "mailbox": "INBOX",
      "from": [{"name": "Alice", "address": "alice@example.com"}],
      "to": [{"address": "me@example.com"}],
      "cc": [],
      "subject": "Lunch?",
      "date": "2026-12-06T11:58:00Z",
      "received_at": "2026-12-06T12:00:00Z",
      "snippet": "Are you free at noon?"
    }
  ],
  "accounts": [
    {"account": "gmail:me@example.com", "provider": "gmail", "status": "ok"},
    {"account": "mailbox:uni", "provider": "imap", "status": "error", "error": "imap login: ..."}
  ]
}
```

| Field | Meaning |
| --- | --- |
| `account` | `gmail:<email>` (lower case) or `mailbox:<alias>`. |
| `id` | Stable per account: the Gmail message id, the JMAP Email id, or `<uidvalidity>:<uid>` for IMAP. |
| `message_id` | The `Message-ID` header, with angle brackets. |
| `thread_id` | Gmail or JMAP thread id; absent for IMAP. |
| `mailbox` | Always `INBOX`. |
| `from`, `to`, `cc` | Parsed addresses (encoded words decoded), at most 50 per list. |
| `date` | The `Date` header (JMAP `sentAt`), RFC 3339 UTC; absent if unparseable. |
| `received_at` | Gmail `internalDate`, JMAP `receivedAt`, IMAP `INTERNALDATE`; RFC 3339 UTC. |
| `snippet` | Plain text, at most 500 characters: Gmail's snippet (entities decoded), JMAP `preview`, or for IMAP the start of the first `text/plain` part (else `text/html`, tags stripped), fetched with a 4 KiB partial `BODY.PEEK`. |

`accounts[].status`:

| Status | Meaning |
| --- | --- |
| `baseline` | No position yet (no cursor, or the account is newly linked). The account is positioned at "now"; no messages. |
| `ok` | Changes since the stored position were read. |
| `reset` | The stored position was invalid (Gmail history `404`, JMAP `cannotCalculateChanges`, IMAP `UIDVALIDITY` changed). The account was re-baselined and the messages received since the stored last-seen time minus one hour were returned by a date search. |
| `error` | The account failed (`error` says why). Its position is copied unchanged into the new cursor; the other accounts proceed. |

#### Event contract

- **Stateless.** All state is in the cursor; the gateway stores nothing. Any
  replica can answer any call.
- **Cursor.** Unpadded base64url of `{"v":1,"accounts":{"<account>": <position>}}`.
  A position holds the Gmail `history_id`, the JMAP `state`, or IMAP
  `uid_validity` and `uid`, plus `last_seen` (the latest returned
  `received_at`, or the baseline time). Clients must treat the cursor as
  opaque. Positions of accounts that are not linked any more are kept, so a
  relinked account resumes.
- **At-least-once.** The returned cursor covers only the messages actually
  returned. Clients deduplicate by `(account, id)`; duplicates can occur
  after a reset or an error.
- **Paging.** If the backlog exceeds `max_messages` (or the size budget), the
  oldest messages across accounts are returned, `has_more` is `true`, and
  each account is positioned just after its last returned message: Gmail at
  the last fully returned history record, JMAP at the exact state of the last
  `Email/changes` batch returned (batches are requested with `maxChanges`),
  IMAP at the last returned UID. A Gmail history record or JMAP batch is
  returned whole, so a single oversized one can exceed `max_messages` when it
  is the first thing returned (every call makes progress). Call again with the
  new cursor until `has_more` is `false`.
- **Reset recovery.** A reset first takes a new baseline, then searches the
  inbox by date from `last_seen - 1h` (24 hours back if there is no
  `last_seen`), oldest first. If that backlog exceeds the limit, the
  position records the search progress (`recover_since`, `recover_ids`) and
  later calls continue it with status `ok` before switching to the new
  baseline. Nothing received between the old position and the new baseline is
  lost.
- **Concurrency.** Accounts are queried in parallel; a slow or failing account
  never blocks the others beyond the deadline.

#### Providers

- **Gmail**: OAuth refresh token flow against `https://oauth2.googleapis.com/token`
  with the connector's client; the access token is cached until 2 minutes
  before it expires, and a `401` drops it and retries once. Changes come from
  `users.history.list` (`historyTypes=messageAdded`, `labelId=INBOX`), details
  from `users.messages.get` (`format=metadata`, headers From, To, Cc,
  Subject, Date, Message-ID; 8 in parallel). Baseline: `users.getProfile`
  `historyId`; when all history was read the position moves to the mailbox's
  current history id. Reset search: `messages.list` with
  `q=in:inbox after:<epoch>`.
- **JMAP**: session at `session-url` or `https://<host>/.well-known/jmap`,
  HTTP Basic auth (`username`, default `email`). `Email/changes` plus
  `Email/get` (back-reference to `/created`), filtered to the inbox mailbox
  found with `Mailbox/query` `role: inbox`. Baseline: `Email/get` with
  `ids: []`. Reset search: `Email/query` `inMailbox` and `after`, sorted by
  `receivedAt` ascending.
- **IMAP**: TLS (port 993 by default), `LOGIN` with `username` (default
  `email`), `EXAMINE INBOX` (read-only, no `\Seen` changes). Changes:
  `UID SEARCH UID <n+1>:*`, then `UID FETCH` of `ENVELOPE`, `INTERNALDATE`,
  `BODYSTRUCTURE` and a partial `BODY.PEEK[<text part>]`. Baseline:
  `UIDNEXT - 1`. Reset search: `SEARCH SINCE` (one day of slack for the
  server's time zone) filtered by `INTERNALDATE`. The connection is closed
  without `LOGOUT` so a stalled server cannot hold the answer.

### Contacts

`contacts_list`, `contacts_get`, `contacts_create` and `contacts_update` use
the Google People API for the linked Google account (same token handling as
Gmail).

Contact:

```json
{
  "resource_name": "people/c123",
  "etag": "%EgUBAi43PRoEAQIFByIM...",
  "names": [{"display_name": "Anna Berger", "given_name": "Anna", "family_name": "Berger", "middle_name": "", "prefix": "", "suffix": ""}],
  "nicknames": ["Anni"],
  "phones": [{"value": "0664 1234567", "canonical": "+436641234567", "type": "mobile"}],
  "emails": [{"value": "anna@example.at", "type": "home"}],
  "organizations": [{"name": "FH OÖ", "title": "Lecturer"}],
  "birthdays": [{"date": "--03-09"}, {"date": "1990-03-09", "text": "9 March"}],
  "addresses": [{"formatted": "Hauptstraße 1\n4020 Linz", "city": "Linz", "postal_code": "4020", "country": "Austria", "type": "home"}],
  "starred": true,
  "updated_at": "2026-11-02T10:20:30Z"
}
```

- `starred` is membership in `contactGroups/starred`.
- `updated_at` is the latest `updateTime` of the person's `CONTACT` sources.
- `deleted: true` appears only for deleted contacts in a sync.
- Birthday `date` is `YYYY-MM-DD` or `--MM-DD` (no year); empty if Google has
  only a year.

| Tool | Input | Output |
| --- | --- | --- |
| `contacts_list` | `page_size` (1-1000, default 200), `page_token`, `request_sync_token`, `sync_token` | `{contacts, next_page_token?, next_sync_token?}` |
| `contacts_get` | `resource_name` | Contact |
| `contacts_create` | `contact` (ContactInput) | Contact |
| `contacts_update` | `resource_name`, `etag`, `contact` (ContactInput) | Contact |

- **Sync.** A full sync pages with `request_sync_token: true`; the last page
  carries `next_sync_token`. Passing `sync_token` returns only changed
  contacts, deleted ones with `deleted: true` (a sync token request always asks
  for the next token). An expired token fails with an error containing
  `sync_token_expired`; run a full sync again.
- **ContactInput** has the fields of Contact without `resource_name`, `etag`,
  `updated_at` and `deleted`; every field is optional. A name's
  `display_name` is written as the unstructured name when no given, family or
  middle name is set. `starred` adds the contact to or removes it from
  `contactGroups/starred` (`contactGroups.members.modify`).
- **Update.** Only the fields present in `contact` are replaced
  (`updatePersonFields` is built from the present keys); an empty list clears
  a field. The `etag` must be the contact's current etag, otherwise the call
  fails with an error containing `etag_mismatch` (also for a `starred`-only
  update, which is checked against a fresh read). After a starred change the
  contact is read again, so the returned etag is current.

### moodle_assignments

Assignments of the linked Moodle account (Moodle REST web services with the
mobile-app token: `core_webservice_get_site_info`,
`core_enrol_get_users_courses`, `mod_assign_get_assignments` in one call for
all courses, and `mod_assign_get_submission_status`, 6 in parallel).

Input: `course_id` (only this course; an error if not enrolled), `past_days`
(0-365, default 14).

Output:

```json
{
  "assignments": [
    {
      "course_id": 1, "course_name": "Math", "assignment_id": 11, "cmid": 111,
      "name": "Exercise 3",
      "due_at": "2026-12-09T12:00:00Z", "cutoff_at": "2026-12-10T12:00:00Z", "allow_from": "2026-12-05T12:00:00Z",
      "url": "https://elearning.example.at/mod/assign/view.php?id=111",
      "submission": {"status": "draft", "graded": false, "last_modified": "2026-12-05T12:00:00Z"}
    }
  ]
}
```

- Included: assignments whose due date is unset, in the future, or at most
  `past_days` days ago. Sorted by due date, earliest first; no due date last.
- `submission.status` is the user's (or, for a team assignment without an own
  submission, the team's) `new`, `draft`, `submitted` or `reopened`; `none`
  if there is no attempt, or if Moodle refused the status for that assignment
  (for example missing permission). `graded` is true when the grading status
  is `graded` or feedback carries a grade.
- Unset dates are omitted.

### moodle_submit_text

Saves an online text submission for an assignment of the linked Moodle
account (`mod_assign_save_submission`), replacing the current online text.

- Input: `{assignment_id, text, finalize?}`. `assignment_id` is the
  `assignment_id` from `moodle_assignments`; `text` is HTML or plain text, at
  most 200 000 bytes.
- By default the submission stays a draft that the user can review in Moodle.
  `finalize: true` also submits it for grading
  (`mod_assign_submit_for_grading`, accepting the submission statement), which
  usually cannot be undone.
- An assignment without drafts submits for grading on every save. The tool
  reads its settings first (`mod_assign_get_assignments`), refuses a draft
  request without writing, and with `finalize: true` does not call
  `mod_assign_submit_for_grading` again.
- Output: `{assignment_id, finalized, submission}` with the submission status
  read back afterwards (same shape as in `moodle_assignments`).
- A Moodle warning (for example "submissions are closed") is a tool error.
  The tool is annotated destructive, so clients ask before calling it.
- Submitted files are kept.

### moodle_submit_files

Uploads files as the file submission of an assignment of the linked Moodle
account. The files go to a new draft area of the user
(`webservice/upload.php`, which needs file upload enabled in the mobile web
service), then `mod_assign_save_submission` points the submission at that
draft area.

- Input: `{assignment_id, files, keep_existing?, finalize?}`. `files` holds 1-20
  entries `{name, content_base64}` or `{name, content_text}` (UTF-8 text files),
  at most 32 MiB together. For anything but small files, `content_base64` should
  be a ref from `gateway__upload_file` (see [File uploads](#file-uploads-gateway__upload_file));
  inline base64 is limited by the 4 MiB request size. `name` is a plain file name (no folders, none of
  `/ \ : * ? " < > |`); names must be unique.
- Before writing, the tool reads the assignment's settings
  (`mod_assign_get_assignments` for all courses) and fails without changing
  anything if the assignment takes no files, if a file is over the
  assignment's size limit, or if the submission would have more files than
  allowed. Moodle would otherwise drop those files without a warning, after
  the old files are gone.
- By default the files replace all files of the submission. With
  `keep_existing: true` the current files are downloaded
  (`webservice/pluginfile.php`, token in the POST body, only from the linked
  site) and uploaded again next to the new ones; a new file with the same name
  replaces the old one. Kept files count toward the 32 MiB and the file count.
- The online text plugin saves whatever the request holds, so the tool sends
  the current online text back. It reads it with `moodlewssettingraw=1` and
  `moodlewssettingfileurl=0`, which return the stored text and format with
  `@@PLUGINFILE@@` references, so the text is saved back unchanged.
- Group assignments: files and text are read from the team submission, which
  is where Moodle saves them.
- `finalize` works as in `moodle_submit_text`. An assignment without drafts
  submits for grading on every save, so the tool requires `finalize: true`
  for it and does not call `mod_assign_submit_for_grading` again.
- Output: `{assignment_id, finalized, files, submission}`; `files` lists every
  file of the submission after saving (`{name, path?, size}`).
- After saving, the tool reads the submission back and fails, before
  finalizing, if a new or kept file is missing (for example a file type the
  assignment does not accept).
- Moodle requests carry the token in the body, and Go resends the body on 307
  and 308 redirects. Moodle requests therefore refuse redirects to another
  host and from https to http.

### Limits and follow-ups

- Gmail reset recovery lists at most 5000 inbox messages in the recovery
  window per call. A larger backlog after an expired history id (Gmail keeps
  history for about a week) could skip the oldest part of that window.
- Messages moved into the IMAP `INBOX` get new UIDs and are reported as new;
  in Gmail and JMAP only newly created messages count.
- IMAP accounts need implicit TLS; `STARTTLS` on port 143 is not supported.
- JMAP and IMAP have no shared session cache; every call fetches the JMAP
  session and opens a new IMAP connection.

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
- a tool call: only `upstreams[].timeout`, which is off by default;
- linking an account: 20 seconds per request to an identity provider or
  Moodle. This is credential acquisition, where timeouts are allowed anyway.

A stdio upstream runs once per replica.

## Limits and follow-ups

- No OAuth to hand-configured upstreams; use static headers. Connectors link their own accounts.
- No prompts, resources or resource subscriptions downstream.
- No relay of upstream server-to-client requests (sampling, elicitation) as
  2026-07-28 `input_required` results.
- stdio progress relay is best effort.
- Allowlists match the key value; there is no per-key name.
