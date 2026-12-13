# RestToMCP

Give an AI agent only the API calls it needs.

List tools in a YAML file. Each one is a single HTTP request. The agent sees a name and typed parameters, never the URL or your keys.

```
Agent  ── MCP ──▶  RestToMCP  ── HTTP + your key ──▶  REST API
```

## Quick start

```sh
go build ./cmd/resttomcp
./resttomcp serve
```

This writes a starter `tools.yaml` and serves `http://127.0.0.1:8080/mcp`.

For Docker, copy `cmd/resttomcp/default_config.yaml` to `tools.yaml`, add `bearer_token: { env: MCP_TOKEN }` under `server:`, and put `MCP_TOKEN=<long random string>` in `.env`:

```sh
docker build -t resttomcp .
docker run -d --name resttomcp -p 127.0.0.1:8080:8080 -v "${PWD}/tools.yaml:/config/tools.yaml:ro" --env-file .env resttomcp
```

Clients then send `Authorization: Bearer <token>`.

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
    params:
      status: { type: string, required: true, enum: [open, shipped] }
    request:
      method: GET
      url: https://api.example.com/v1/orders
      query: { status: "{{ params.status }}" }
      headers: { Authorization: "Bearer {{ secrets.API_KEY }}" }
```

Run `./resttomcp check` to validate a config. [`default_config.yaml`](cmd/resttomcp/default_config.yaml) has more examples, including a POST.

The starter tools call free public APIs. Open-Meteo (`weather`, `find_place`) is for [non-commercial use only](https://open-meteo.com/en/terms).

_Built with Claude; architected and reviewed by a human._
