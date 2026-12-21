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

Binaries for Linux, Windows and macOS are on the [releases page](https://github.com/aaronburt/rest-to-mcp/releases/latest), each scanned with VirusTotal (links in the release notes), and the image is `ghcr.io/aaronburt/rest-to-mcp:latest`.

Copy `cmd/resttomcp/default_config.yaml` to `tools.yaml`, add `bearer_token: { env: MCP_TOKEN }` under `server:`, and copy `.env.example` to `.env` with a long random `MCP_TOKEN`, then start it:

```sh
docker compose up -d
```

The [`compose.yaml`](compose.yaml) pulls the published image. Or build it yourself by swapping `image:` for `build: .`.

> **Local only by default.** `compose.yaml` publishes the port as `127.0.0.1:8080:8080`, so only the machine running it can connect. To host it externally, change it to `"8080:8080"` and put HTTPS in front (e.g. a reverse proxy), because the bearer token is otherwise sent in plain text. Always set `bearer_token` when you do.

> **No token behind a trusted front door.** Some hosts (Cloud Run with IAM required, for example) authenticate callers before the request reaches the container, so a bearer token adds nothing. Set `unsafe_no_auth: true` under `server:` to allow listening beyond loopback with no token. Anyone who can reach the port can then call every tool exposed to the `default` profile, so never use it on a publicly reachable address, and it cannot be combined with `bearer_token` or `agents`. A warning is logged at startup.

Copy [`.env.example`](.env.example) to `.env` for the token and the logging settings. Clients then send `Authorization: Bearer <token>`. Every push to `main` publishes a new `vMAJOR.MINOR` release; the major comes from the `VERSION` file.

## Serverless and encrypted config

Hosts such as Cloud Run have no persistent disk, and each instance has its own temporary one. For those, publish the config **encrypted** and point `--config` at it. The server holds only the key, so the key never appears in the config.

```sh
resttomcp encrypt --config tools.yaml --out tools.enc
# upload tools.enc to a bucket or any HTTPS URL, then:
export RESTTOMCP_SERVERLESS_KEY=$(cat tools.key)
resttomcp serve --config https://storage.googleapis.com/my-bucket/tools.enc
```

`encrypt` needs a key. It uses `RESTTOMCP_SERVERLESS_KEY` if that is set. Otherwise it reads `--key-file` (default `tools.key`), and if that file doesn't exist yet it makes a new key and saves it there (mode 0600, never overwritten). So the first run creates the key and every later run reuses it, which keeps the server's key valid. Keep `tools.key` out of git (`*.key` is in `.gitignore`) and store its contents in Secret Manager or similar. `resttomcp keygen` still prints a key if you'd rather make one yourself.

`--config` can be an `https://` URL (`http://` only for localhost) or a local `.enc` file. The file is AES-256-GCM encrypted, so it only opens with the key: a file that decrypts was made by someone holding the key, and nobody else can read or alter it. `encrypt` refuses a config the server would reject.

- **Live updates.** The server checks the URL every 30 seconds and swaps in a newer valid config without a restart, so new tools appear on the next agent request. A file that fails to fetch, decrypt or validate is logged and the running config keeps serving. Rate-limit counters and issued OAuth tokens reset on a reload, and `listen` only changes on restart.
- **Versions.** Each file carries a version (default: the time of `encrypt`, or set `--version N`). The server ignores any version that is not newer than the running one, so an old file can't be replayed. The version is authenticated, so it can't be edited.
- **Startup.** If the first fetch or decrypt fails, the server refuses to start.
- **Secrets.** API keys still come from `env` or `file` as usual and are not stored in the config.

| Env var | Purpose |
| --- | --- |
| `RESTTOMCP_SERVERLESS_KEY` | Required. The key from `keygen`. Store it in Secret Manager or similar. |
| `RESTTOMCP_SERVERLESS_KEY_PREVIOUS` | Optional. The old key while rotating: set both, re-encrypt with the new key, then remove it. |
| `RESTTOMCP_SERVERLESS_AUTH` | Optional. Sent as the `Authorization` header, for a private endpoint. |
| `RESTTOMCP_SERVERLESS_POLL` | Optional. How often to check, minimum `5s`, default `30s`. |

On Cloud Run, pass the URL as the container arg and the key from Secret Manager:

```yaml
args:
  - serve
  - --config
  - https://storage.googleapis.com/my-bucket/tools.enc
  - --listen
  - 0.0.0.0:8080
env:
  - name: RESTTOMCP_SERVERLESS_KEY
    valueFrom:
      secretKeyRef:
        name: resttomcp-key
        key: latest
```

## Verifying a download

Binaries and the image are built by GitHub Actions from this repo and carry signed [build provenance](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations). Check them with the [GitHub CLI](https://cli.github.com/):

```sh
gh attestation verify resttomcp-linux-amd64 -R aaronburt/rest-to-mcp
gh attestation verify oci://ghcr.io/aaronburt/rest-to-mcp:latest -R aaronburt/rest-to-mcp
```

Each release also has a `SHA256SUMS` file (`sha256sum -c SHA256SUMS --ignore-missing`).

> **Antivirus false positive (known issue).** Microsoft Defender's machine-learning engine sometimes flags a release binary as `Trojan:Script/Wacatac.*!ml`, and which one varies from release to release. This is a false positive: `!ml` is a cloud model's guess about new, unsigned programs, not a signature match, and no other engine on VirusTotal flags the files (each release links its scan). The attestation above shows GitHub built it from this source. If Defender blocks a file, verify it as above, then allow it or build from source with `go build ./cmd/resttomcp`.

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

## Metrics

Prometheus metrics are **off by default**. To enable `GET /metrics`, set a dedicated bearer token under `server.metrics_token` (`env` or `file`):

```yaml
server:
  metrics_token: { env: METRICS_TOKEN }
```

Scrapers must send `Authorization: Bearer <token>` (MCP/agent tokens are rejected). Exposes `resttomcp_calls_total`, `resttomcp_call_duration_seconds`, `resttomcp_retries_total`, `resttomcp_auth_rejected_total`, `resttomcp_tool_denied_total`, `resttomcp_cache_entries`, `resttomcp_oauth_tokens`, and `resttomcp_config_version`. On Cloud Run, pair with the Managed Service for Prometheus sidecar or use Cloud Logging log-based metrics.

## Admin page

A read-only status page is available at `/admin`. It is **off by default** and **read-only by design**: it only answers `GET` and `HEAD`, has no forms, and cannot change the config, tokens, limits or profiles, so it is safe to leave enabled on hosts such as Cloud Run. Change the config the way you already do (the file, or a new encrypted version) and the page reflects it.

```yaml
server:
  admin_token:
    env: ADMIN_TOKEN
```

Open `/admin` in a browser and sign in with any user name and the admin token as the password, or send `Authorization: Bearer <token>`. The token must differ from every MCP, agent and metrics token, and none of those open the page. Over plain HTTP the token travels in clear text, so use HTTPS or a loopback address.

It shows:

- **Overview.** The config version and when it loaded, a banner if the last live reload failed or a tool is hidden, the server's auth mode and the defaults.
- **Tools.** Each tool's profiles, request template (header and body *names* only, never values), limits with how much of each is used right now, cache state, hints, input schema and counts of calls by outcome.
- **Access.** Which tools each profile can see, and every agent and OAuth client with its profile and limits. Tokens and secrets are never shown.
- **Recent calls.** The last 200 calls (agent, tool, outcome, status, duration), held in memory only, so they are lost on restart and each instance keeps its own. Arguments are left out unless you also set `admin_show_args: true`, and then secrets are masked as in the request log.

The same data is available as JSON at `/admin/api/state`.

## Client ID and secret

Some MCP clients, such as Claude custom connectors, ask for an OAuth client ID and client secret instead of a bearer token. Define them under `server.clients`:

```yaml
server:
  clients:
    claude-connector:
      client_id: claude-connector
      client_secret:
        env: CLIENT_SECRET_CLAUDE   # or file: /run/secrets/claude_secret
      profile: readonly
      requests_per_minute: 10
```

The key is the name shown as `agent` in the request log. `profile` and the rate limits work as they do for agents, and `clients` can be used alongside `bearer_token` and `agents`. The client ID is not secret; the secret must be set and is never logged.

A client swaps its ID and secret for a bearer token at `POST /oauth/token` (OAuth 2.0 client credentials grant, credentials by HTTP Basic or in the form body). The token lasts one hour, is kept in memory, and is used as `Authorization: Bearer <token>` on `/mcp`. Discovery documents are served at `/.well-known/oauth-authorization-server` and `/.well-known/oauth-protected-resource`. Behind a proxy, set `server.public_url` (recommended, e.g. `https://mcp.example.com`) or send `X-Forwarded-Proto` so the URLs say `https` without trusting incoming `Host` headers. Use TLS: the secret crosses the network.

### Authorization code flow (Gemini Enterprise and similar)

Some connectors, such as Gemini Enterprise, sign in with the authorization code flow instead. Add the exact redirect URL the connector shows you:

```yaml
server:
  clients:
    gemini:
      client_id: gemini
      client_secret:
        env: CLIENT_SECRET_GEMINI
      profile: readonly
      redirect_uris:
        - https://connector.example.com/oauth/callback  # the redirect URL your connector shows
```

Then set the connector's Authorization URL to `https://<host>/oauth/authorize` and its Token URL to `https://<host>/oauth/token`, with the client ID and secret (HTTP Basic or form body both work). PKCE with `S256` is required: send `code_challenge` with `code_challenge_method=S256` and the matching `code_verifier` at the token step. There is no sign-in page: `/oauth/authorize` approves any request whose client ID and redirect URL match the config, and the one-minute, single-use code is worthless without the client secret. Clients without `redirect_uris` keep client credentials only.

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
- Calls to a tool that exists but isn't allowed for the caller's profile are logged as `tool_denied` (agent, profile, tool). The caller only sees the unknown-tool error.
- A caller with no `profile` (the legacy `bearer_token`, an agent without one, or any caller when no token is set) has the profile `default`, so list `default` to expose a tool to them.
- The valid profile names are `default` plus every `profile` an agent uses. `check` and `serve` reject a tool that lists any other name, which catches typos.

## Limits

Each tool call is capped so a slow or huge upstream reply can't tie the server up. Set them under `defaults` and override per tool:

```yaml
defaults:
  timeout: 10s                # the whole upstream call, including reading the reply
  max_response_bytes: 65536   # the rest is dropped and the result says so
  requests_per_minute: 5
  requests_per_hour: 60

server:
  agents:
    cursor:
      env: TOKEN_CURSOR
      profile: readonly
      requests_per_minute: 10   # this agent's calls across all tools

tools:
  - name: search_orders
    timeout: 3s
    max_response_bytes: 16384
    # ...
```

An agent's limits are checked together with the tool's, and a call turned away by either uses up neither, so one noisy agent can't drain a tool's budget for everyone else. Incoming MCP requests are capped at 1 MiB.

> **Single-instance in-memory state.** Rate-limit counters, response caches, issued OAuth tokens, and authorization codes are stored in memory per process and reset on restart or encrypted-config reload. Across multiple replicas (for example, Cloud Run autoscaling), rate limits apply per instance and OAuth tokens issued by one instance are not recognized by another. On Cloud Run, set `--max-instances=1` if you use `server.clients` (OAuth) or need strict global rate limits.

## Tool hints

Each tool tells MCP clients how risky it is, so a client can ask the user before running something that changes data. The hints come from `request.method`:

| Method | read-only | destructive | idempotent |
| --- | --- | --- | --- |
| `GET` | yes | no | yes |
| `PUT`, `DELETE` | no | yes | yes |
| `POST`, `PATCH` | no | yes | no |

Every tool is also marked `open_world` (it calls an outside API). Override any of these per tool with a `hints:` block:

```yaml
tools:
  - name: search_orders
    description: Find orders with a long filter that has to go in a POST body.
    hints:
      read_only: true
    request:
      method: POST
      url: https://api.example.com/v1/orders/search
  - name: add_note
    description: Append a note to an order.
    hints:
      destructive: false
    request:
      method: POST
      url: https://api.example.com/v1/orders/notes
```

`read_only` is only allowed on `GET` and `POST` tools and can't be combined with `destructive: true`. Hints are advisory: clients decide what to do with them, and RestToMCP does not block calls because of them. Use `profiles` to actually restrict who can call a tool.

## Retries

Retries are off by default (`0`). Set `retries: N` under `defaults` or per tool to retry `GET` requests up to `N` times on HTTP `429`/`502`/`503`/`504` or network errors, honoring `Retry-After` (capped at `5s`) with exponential backoff (`200ms` base) within the tool's `timeout`. Set `retries: 0` on a tool to opt out of a non-zero default. Explicit `retries > 0` is rejected on non-`GET` tools (`defaults.retries` is ignored on them).

## Caching

To save quota on free or rate-limited APIs, set `cache_ttl` (a Go duration such as `30s`, `5m`, or `1h`) under `defaults` or on individual tools. Caching is off by default (`0s`); set `cache_ttl: 0s` on a tool to opt out of a non-zero default.

- Only successful (`ok`) responses are cached; errors and non-2xx replies are not.
- Cache hits return without calling the upstream API, do not consume tool or agent rate-limit budgets, and add `"cached": true` to the `tool_call` log line.
- Cached responses live in memory only (capped at 512 entries per tool; expired entries are swept first, then the earliest-expiring entry is evicted) and reset on restart or encrypted-config reload.
- When `client_header` secrets are configured, their values are hashed into the cache key (SHA-256) so callers with different headers never share cached responses.
- `cache_ttl` can be set on any HTTP method when explicitly desired (for example, read-only `POST` search endpoints).

## Config schema

[`schema/resttomcp.schema.json`](schema/resttomcp.schema.json) is a JSON Schema listing every option with its description and default. Editors with the YAML language server (VS Code's YAML extension and others) use it for completion and checking when the config starts with:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/aaronburt/rest-to-mcp/main/schema/resttomcp.schema.json
```

[`examples/full.yaml`](examples/full.yaml) uses every option. Tests keep the schema in step with the code: they validate all examples against it and fail if the config gains a key the schema doesn't list.

Run `./resttomcp check` to validate a config. It lists each tool with the request it calls and its input schema.

To see exactly what a tool would send for a given set of arguments, without calling the API, dry-run it:

```sh
./resttomcp check --tool weather --args '{"town": "New York"}'
```

```text
dry run of tool weather (nothing was sent)
  GET https://api.example.com/w/New%20York?k={{ secrets.K }}
  Accept: application/json, text/plain
  ...
```

The arguments go through the same validation as a real call, so a missing or invalid one is reported. Secrets are never printed; they show as `{{ secrets.NAME }}`, and so does a secret the MCP client supplies in a header. `check` still needs the environment variables and files your secrets point at, so it also confirms they exist. [`default_config.yaml`](cmd/resttomcp/default_config.yaml) has more examples, including a POST.

The starter tools call free public APIs. Open-Meteo (`weather`, `find_place`) is for [non-commercial use only](https://open-meteo.com/en/terms).

_Built with Claude; architected and reviewed by a human._
