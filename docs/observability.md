# Logging, metrics and admin page

## Logging

Every tool call is logged to stdout, one JSON line each (`docker compose logs -f`):

```json
{"time":"2026-12-13T18:27:27Z","level":"INFO","msg":"tool_call","agent":"cursor","profile":"readonly","client":"cursor/1.2","tool":"search_orders","outcome":"ok","status":200,"duration_ms":143,"args":{"status":"open"}}
```

`outcome` is `ok`, `rejected` (bad arguments), `rate_limited`, `upstream_error` (non-2xx, see `status`) or `error`. Requests with a wrong bearer token are logged as `auth_rejected` with the caller's IP, never the token.

Set these in `.env`: `LOG_REQUESTS=false` turns it off, `LOG_FORMAT=text` gives `key=value` lines, `LOG_ARGS=false` leaves the arguments out. Secrets and tokens are never logged; any secret value that shows up in the arguments is replaced with `***`.

To tell agents apart, give each its own token under `server.agents`. The key is the name shown as `agent`, and `bearer_token` keeps working (shown as `default`). Each line also shows the agent's `profile` (see [Profiles](authentication.md#profiles)).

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

