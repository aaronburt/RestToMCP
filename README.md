# Rest to MCP

[![Release](https://img.shields.io/github/v/release/aaronburt/rest-to-mcp)](https://github.com/aaronburt/rest-to-mcp/releases/latest)
[![Build](https://img.shields.io/github/actions/workflow/status/aaronburt/rest-to-mcp/release.yml?branch=main)](https://github.com/aaronburt/rest-to-mcp/actions/workflows/release.yml)
[![Go](https://img.shields.io/github/go-mod/go-version/aaronburt/rest-to-mcp)](go.mod)
[![License](https://img.shields.io/github/license/aaronburt/rest-to-mcp)](LICENSE)
[![Docker](https://img.shields.io/badge/ghcr.io-aaronburt%2Frest--to--mcp-2496ED?logo=docker&logoColor=white)](https://github.com/aaronburt/rest-to-mcp/pkgs/container/rest-to-mcp)

Give an AI agent only the API calls it needs.

List tools in a YAML file. Each one is a single HTTP request. The agent sees a name and typed parameters, never the URL or your keys.

```
Agent  ── MCP ──▶  Rest to MCP  ── HTTP + your key ──▶  REST API
```

## Quick start

1. Copy [`cmd/resttomcp/default_config.yaml`](cmd/resttomcp/default_config.yaml) to `tools.yaml` and add a token under `server:`:

   ```yaml
   server:
     bearer_token:
       env: MCP_TOKEN
   ```

2. Copy [`.env.example`](.env.example) to `.env` and set `MCP_TOKEN` to a long random value.
3. Start it:

   ```sh
   docker compose up -d
   ```

The server listens on `127.0.0.1:8080` and clients send `Authorization: Bearer <token>`. Binaries for Linux, Windows and macOS are on the [releases page](https://github.com/aaronburt/rest-to-mcp/releases/latest), and the image is `ghcr.io/aaronburt/rest-to-mcp:latest`. To host it beyond your own machine, read [Deployment](docs/deployment.md) first.

## A tool

```yaml
version: 1
tools:
  - name: search_orders
    description: Find orders by status.
    profiles:
      - default
    params:
      status:
        type: string
        required: true
        enum:
          - open
          - shipped
    request:
      method: GET
      url: https://api.example.com/v1/orders
      query:
        status: "{{ params.status }}"
      headers:
        Authorization: "Bearer {{ secrets.API_KEY }}"
```

Run `./resttomcp check` to validate your config. See [examples/](examples/) for more.

## Docs

- [Deployment](docs/deployment.md)
- [Serverless and encrypted config](docs/serverless.md)
- [Verifying a download](docs/verifying-downloads.md)
- [Configuration](docs/configuration.md): limits, tool hints, retries, caching, schema
- [Authentication and profiles](docs/authentication.md)
- [Logging, metrics and admin page](docs/observability.md)

_Built with Claude; architected and reviewed by a human._
