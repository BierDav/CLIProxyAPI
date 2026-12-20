FROM golang:1.26-bookworm AS builder

WORKDIR /app

RUN apt-get update && apt-get install -y --no-install-recommends build-essential git && rm -rf /var/lib/apt/lists/*

COPY go.mod go.sum ./

RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

RUN CGO_ENABLED=1 GOOS=linux go build -buildvcs=false -ldflags="-s -w -X 'main.Version=${VERSION}' -X 'main.Commit=${COMMIT}' -X 'main.BuildDate=${BUILD_DATE}'" -o ./CLIProxyAPI ./cmd/server/

# MCP gateway connector servers (fork patch "mcp-gateway", docs/mcp-gateway.md).
# Each is pinned to a reviewed version and runs as a stdio child of the proxy.

# mailbox-mcp (github.com/jgalea/mailbox-mcp, 0.13.1), MIT, built from its lockfile.
FROM node:22-bookworm-slim@sha256:be979e5523c76fa4d5ca4ebd3099078f220aa47ec39c48ad5b5df9314debd6eb AS mailbox-mcp
ARG MAILBOX_MCP_COMMIT=043fcd256db209e8a4d9667b7daadde6fbfb1d99
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
RUN git clone https://github.com/jgalea/mailbox-mcp /opt/mailbox-mcp && cd /opt/mailbox-mcp && git checkout --detach "${MAILBOX_MCP_COMMIT}" \
    && npm ci --ignore-scripts && npm run build && npm prune --omit=dev && rm -rf .git tests src

# workspace-mcp (github.com/taylorwilsdon/google_workspace_mcp), MIT, in a
# relocatable uv-managed Python.
FROM ghcr.io/astral-sh/uv:0.13.9@sha256:d3b601f0c7b118bc1753febf7c41cc80981df678445e0254284eecf84db79a7d AS uv
FROM debian:bookworm AS workspace-mcp
ARG WORKSPACE_MCP_VERSION=2.6.0
COPY --from=uv /uv /usr/local/bin/uv
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
ENV UV_PYTHON_INSTALL_DIR=/opt/python UV_TOOL_DIR=/opt/uv-tools UV_TOOL_BIN_DIR=/opt/uv-bin UV_COMPILE_BYTECODE=1
RUN uv tool install --python 3.12 "workspace-mcp==${WORKSPACE_MCP_VERSION}" \
    && ln -s "$(uv python find 3.12)" /opt/python/python3

# Moodle-MCP (github.com/Faixiang/Moodle-MCP, 1.4.0), MIT, one standard-library
# Python file.
FROM debian:bookworm AS moodle-mcp
ARG MOODLE_MCP_COMMIT=1546a7009b0111c1a48ee5f736e89772ec08dd5c
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
# --no-checkout: upstream commits README.md with CRLF under eol=lf, so a checked-out
# clone looks modified and the pinned checkout aborts.
RUN git clone --no-checkout https://github.com/Faixiang/Moodle-MCP /src && cd /src && git checkout --detach "${MOODLE_MCP_COMMIT}" \
    && mkdir -p /opt/moodle-mcp && cp server.py LICENSE /opt/moodle-mcp/

# ghome (github.com/piekstra/google-home-cli, 0.10.0), MIT: Google Home over the
# Home app's private API, as the upstream "googlehome" (docs/mcp-gateway.md,
# "Google Home"). Patched (gateway.patch) to take its credential from
# GHOME_MASTER_TOKEN, since the container has no keychain, and to answer faster.
FROM rust:1.97-bookworm@sha256:0e2bcaef56d041a486784e54104a81aebe0da44bd03019bd70bc0401e42e4a97 AS ghome
ARG GHOME_COMMIT=ae82aa51c4395df2487d0f47934405ce0e39f9e8
RUN apt-get update && apt-get install -y --no-install-recommends libdbus-1-dev pkg-config && rm -rf /var/lib/apt/lists/*
COPY internal/mcpgateway/ghome/gateway.patch /tmp/gateway.patch
RUN git clone https://github.com/piekstra/google-home-cli /src && cd /src && git checkout --detach "${GHOME_COMMIT}" \
    && git apply /tmp/gateway.patch \
    && cargo build --release --locked --bin ghome \
    && mkdir -p /opt/ghome && cp target/release/ghome LICENSE /opt/ghome/

FROM debian:bookworm

RUN apt-get update && apt-get install -y --no-install-recommends tzdata ca-certificates libdbus-1-3 && rm -rf /var/lib/apt/lists/*

RUN mkdir /CLIProxyAPI

COPY --from=builder ./app/CLIProxyAPI /CLIProxyAPI/CLIProxyAPI

COPY config.example.yaml /CLIProxyAPI/config.example.yaml

COPY --from=moodle-mcp /opt/moodle-mcp /opt/moodle-mcp
COPY --from=ghome /opt/ghome /opt/ghome
COPY --from=mailbox-mcp /usr/local/bin/node /usr/local/bin/node
COPY --from=mailbox-mcp /opt/mailbox-mcp /opt/mailbox-mcp
COPY --from=workspace-mcp /opt/python /opt/python
COPY --from=workspace-mcp /opt/uv-tools /opt/uv-tools
RUN ln -s /opt/uv-tools/workspace-mcp/bin/workspace-mcp /usr/local/bin/workspace-mcp \
    && ln -s /opt/ghome/ghome /usr/local/bin/ghome \
    && printf '#!/bin/sh\nexec /usr/local/bin/node /opt/mailbox-mcp/dist/server.js "$@"\n' > /usr/local/bin/mailbox-mcp \
    && printf '#!/bin/sh\nexec /opt/python/python3 /opt/moodle-mcp/server.py "$@"\n' > /usr/local/bin/moodle-mcp \
    && chmod 755 /usr/local/bin/mailbox-mcp /usr/local/bin/moodle-mcp

WORKDIR /CLIProxyAPI

EXPOSE 8317

ENV TZ=Asia/Shanghai

RUN cp /usr/share/zoneinfo/${TZ} /etc/localtime && echo "${TZ}" > /etc/timezone

CMD ["./CLIProxyAPI"]
