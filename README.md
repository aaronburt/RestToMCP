# RestToMCP

[![Release](https://img.shields.io/github/v/release/aaronburt/RestToMCP)](https://github.com/aaronburt/RestToMCP/releases/latest)
[![Build](https://img.shields.io/github/actions/workflow/status/aaronburt/RestToMCP/release.yml?branch=main)](https://github.com/aaronburt/RestToMCP/actions/workflows/release.yml)
[![Go](https://img.shields.io/github/go-mod/go-version/aaronburt/RestToMCP)](go.mod)
[![License](https://img.shields.io/github/license/aaronburt/RestToMCP)](LICENSE)
[![Docker](https://img.shields.io/badge/ghcr.io-aaronburt%2Fresttomcp-2496ED?logo=docker&logoColor=white)](https://github.com/aaronburt/RestToMCP/pkgs/container/resttomcp)

Give an AI agent only the API calls it needs.

List tools in a YAML file. Each one is a single HTTP request. The agent sees a name and typed parameters, never the URL or your keys.

```
Agent  ── MCP ──▶  RestToMCP  ── HTTP + your key ──▶  REST API
```

## Quick start

Binaries for Linux, Windows and macOS are on the [releases page](https://github.com/aaronburt/RestToMCP/releases/latest), each scanned with VirusTotal (links in the release notes), and the image is `ghcr.io/aaronburt/resttomcp:latest`.

Copy `cmd/resttomcp/default_config.yaml` to `tools.yaml`, add `bearer_token: { env: MCP_TOKEN }` under `server:`, and copy `.env.example` to `.env` with a long random `MCP_TOKEN`, then start it:

```sh
docker compose up -d
```

The [`compose.yaml`](compose.yaml) pulls the published image. Or build it yourself by swapping `image:` for `build: .`.

> **Local only by default.** `compose.yaml` publishes the port as `127.0.0.1:8080:8080`, so only the machine running it can connect. To host it externally, change it to `"8080:8080"` and put HTTPS in front (e.g. a reverse proxy), because the bearer token is otherwise sent in plain text. Always set `bearer_token` when you do.

Copy [`.env.example`](.env.example) to `.env` for the token and the logging settings. Clients then send `Authorization: Bearer <token>`. Every push to `main` publishes a new `vMAJOR.MINOR` release; the major comes from the `VERSION` file.

## Verifying a download

Binaries and the image are built by GitHub Actions from this repo and carry signed [build provenance](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations). Check them with the [GitHub CLI](https://cli.github.com/):

```sh
gh attestation verify resttomcp-linux-amd64 -R aaronburt/RestToMCP
gh attestation verify oci://ghcr.io/aaronburt/resttomcp:latest -R aaronburt/RestToMCP
```

Each release also has a `SHA256SUMS` file (`sha256sum -c SHA256SUMS --ignore-missing`).

## Configuration

```yaml
version: 1
instructions: Use these tools only for what the user asked.
defaults: { requests_per_minute: 5, requests_per_hour: 60 }
secrets:
  API_KEY: { env: EXAMPLE_API_KEY }
tools:
  - name: search_orders
    description: Find orders by status.
    profiles:
      - default
    params:
      status: { type: string, required: true, enum: [open, shipped] }
    request:
      method: GET
      url: https://api.example.com/v1/orders
      query: { status: "{{ params.status }}" }
      headers: { Authorization: "Bearer {{ secrets.API_KEY }}" }
```

## Logging

Every tool call is logged to stdout, one JSON line each (`docker compose logs -f`):

```json
{"time":"2026-12-13T18:27:27Z","level":"INFO","msg":"tool_call","agent":"cursor","profile":"readonly","client":"cursor/1.2","tool":"search_orders","outcome":"ok","status":200,"duration_ms":143,"args":{"status":"open"}}
```

`outcome` is `ok`, `rejected` (bad arguments), `rate_limited`, `upstream_error` (non-2xx, see `status`) or `error`. Requests with a wrong bearer token are logged as `auth_rejected` with the caller's IP, never the token.

Set these in `.env`: `LOG_REQUESTS=false` turns it off, `LOG_FORMAT=text` gives `key=value` lines, `LOG_ARGS=false` leaves the arguments out. Secrets and tokens are never logged; any secret value that shows up in the arguments is replaced with `***`.

To tell agents apart, give each its own token under `server.agents`. The key is the name shown as `agent`, and `bearer_token` keeps working (shown as `default`). Each line also shows the agent's `profile` (see [Profiles](#profiles)).

`client` is the name and version the MCP client reports about itself. Not every client sends it, and it can be faked, so rely on `agent`.

## Profiles

Profiles limit which tools an agent can use. Give each agent a token and a profile, then list the profiles that may use each tool:

```yaml
server:
  bearer_token:
    env: MCP_TOKEN            # profile "default"
  agents:
    claude-desktop:
      env: TOKEN_CLAUDE_DESKTOP
      profile: full
    cursor:
      env: TOKEN_CURSOR
      profile: readonly
    ci-bot:
      env: TOKEN_CI           # no profile, so "default"

tools:
  - name: search_orders
    profiles:
      - readonly
      - full
    # ...
  - name: create_order
    profiles:
      - full                  # cursor and ci-bot never see this tool
    # ...
```

- `tools/list` returns only the tools the caller's profile allows. Calling any other tool fails with the same "unknown tool" error as a name that doesn't exist, so its existence isn't revealed.
- **A tool with no `profiles` is hidden from everyone.** The server prints an `ERROR` line at startup (and `resttomcp check` does too) naming each one, and carries on without them.
- A caller with no `profile` (the legacy `bearer_token`, an agent without one, or any caller when no token is set) has the profile `default`, so list `default` to expose a tool to them.
- The valid profile names are `default` plus every `profile` an agent uses. `check` and `serve` reject a tool that lists any other name, which catches typos.

Run `./resttomcp check` to validate a config. [`default_config.yaml`](cmd/resttomcp/default_config.yaml) has more examples, including a POST.

The starter tools call free public APIs. Open-Meteo (`weather`, `find_place`) is for [non-commercial use only](https://open-meteo.com/en/terms).

_Built with Claude; architected and reviewed by a human._
