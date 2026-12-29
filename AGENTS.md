# CLIProxyAPI

This is the [custom fork](docs/custom-fork.md). Work against the fork's
default branch. Record changes to upstream files in [the ledger](.fork-kit.toml).
`cmd/server/` starts the Go proxy. For configuration use
[the example](config.example.yaml). Never commit local auth or environment data.

- Before Go changes read [the implementation rules](docs/skill/go.md),
  including translator permissions, dependency choices and timeouts.
- Keep shared credential rules in the SDK. Keep payload rules as the last
  semantic step before sending an upstream request. Preserve canonical
  thinking configuration before provider translation.
- For MCP changes read [the gateway contract](docs/mcp-gateway.md).
  Leave deprecated management endpoints alone except for compile fixes.
- Format Go changes with `gofmt`, run the affected tests with `go test`
  and verify the server builds with `go build -o test-output ./cmd/server`.
  Remove the temporary binary.
