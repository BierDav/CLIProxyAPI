# Channel model prefixes

Fork patch `channel-model-prefix` (`.fork-kit.toml`).

Every OAuth account of a listed channel also serves its models as
`<channel prefix>/<model>`, a pool over all accounts of that channel, the way
Copilot serves `copilot/<model>`. An account that has its own prefix (the
`prefix` of its auth file, set in the panel's prefix/proxy editor) is reached
by that prefix alone, and its prefix replaces the channel prefix instead of
stacking on it.

```yaml
channel-model-prefix:
  codex: "codex"
  claude: "claude"
  antigravity: "agy"
```

These are the defaults when a configuration file has no `channel-model-prefix`
section (or an empty one); the next configuration save through the management
API writes them into the file. A channel whose prefix is `""` gets no channel
names, so set every listed channel to `""` to turn the feature off. Channels are
OAuth model alias channels (`codex`, `claude`, `antigravity`, `vertex`, `xai`,
...); API key credentials never get a channel prefix.

With two Codex accounts, one with the prefix `codex-david`:

| Model | Served by |
| --- | --- |
| `gpt-6.2-sol` | both accounts (unchanged) |
| `codex/gpt-6.2-sol` | both accounts |
| `codex-david/gpt-6.2-sol` | only the `codex-david` account |

## Rules

- Each upstream model of an account is published as itself (unchanged) and as
  `<channel>/<model>`. Configured aliases are published as written and get no
  channel copy, so a per-account alias stays the only name for it.
- An alias that already starts with `<channel>/`, such as
  `{name: gpt-6.2-sol, alias: codex/gpt-6.2-sol}` under `oauth.model-alias`,
  is the channel name of that model. An account prefix then gives
  `codex-david/gpt-6.2-sol`, not `codex-david/codex/gpt-6.2-sol`. Those
  aliases are no longer needed, but they keep working.
- A request for `<account>/<rest>` resolves like `<channel>/<rest>` on that
  account, so it reaches the same aliases.
- A request for `<channel>/<model>` first resolves through the aliases with
  the full name; if none matches, the channel prefix is removed and the rest
  resolves through the aliases or is the upstream model. Thinking suffixes such
  as `(high)` are kept.
- With `routing.force-model-prefix: true`, an account with its own prefix
  serves only `<account prefix>/<model>`, as before.
- `account-prefix-only: [claude]` does the same for the listed providers only,
  OAuth logins and API keys: `claude-opus-5-6` and `claude/claude-opus-5-6` are
  unknown models, `claude-alex/claude-opus-5-6` works. An account without a
  prefix keeps its plain and channel names.
- `prefixed-names-only: true` drops the plain name of every model that has a
  prefixed one, for every provider: `gpt-6.2-sol` is unknown, `codex/gpt-6.2-sol`
  and `codex-david/gpt-6.2-sol` work. Models with only a plain name keep it.
- The management panel names an account by its prefix (credential listing
  field `prefix`), on the credential card and on the quota page.

Changing the section reloads the model registrations of every credential.
