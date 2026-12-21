# Configuration

Tools, secrets and defaults live in one YAML file. A small example:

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

[`schema/resttomcp.schema.json`](../schema/resttomcp.schema.json) is a JSON Schema listing every option with its description and default. Editors with the YAML language server (VS Code's YAML extension and others) use it for completion and checking when the config starts with:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/aaronburt/rest-to-mcp/main/schema/resttomcp.schema.json
```

[`examples/full.yaml`](../examples/full.yaml) uses every option. Tests keep the schema in step with the code: they validate all examples against it and fail if the config gains a key the schema doesn't list.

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

The arguments go through the same validation as a real call, so a missing or invalid one is reported. Secrets are never printed; they show as `{{ secrets.NAME }}`, and so does a secret the MCP client supplies in a header. `check` still needs the environment variables and files your secrets point at, so it also confirms they exist. [`default_config.yaml`](../cmd/resttomcp/default_config.yaml) has more examples, including a POST.

The starter tools call free public APIs. Open-Meteo (`weather`, `find_place`) is for [non-commercial use only](https://open-meteo.com/en/terms).
