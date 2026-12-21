# Deployment

Binaries for Linux, Windows and macOS are on the [releases page](https://github.com/aaronburt/rest-to-mcp/releases/latest), each scanned with VirusTotal (links in the release notes), and the image is `ghcr.io/aaronburt/rest-to-mcp:latest`.

Copy [`cmd/resttomcp/default_config.yaml`](../cmd/resttomcp/default_config.yaml) to `tools.yaml`, add `bearer_token: { env: MCP_TOKEN }` under `server:`, and copy `.env.example` to `.env` with a long random `MCP_TOKEN`, then start it:

```sh
docker compose up -d
```

The [`compose.yaml`](../compose.yaml) pulls the published image. Or build it yourself by swapping `image:` for `build: .`.

> **Local only by default.** `compose.yaml` publishes the port as `127.0.0.1:8080:8080`, so only the machine running it can connect. To host it externally, change it to `"8080:8080"` and put HTTPS in front (e.g. a reverse proxy), because the bearer token is otherwise sent in plain text. Always set `bearer_token` when you do.

> **No token behind a trusted front door.** Some hosts (Cloud Run with IAM required, for example) authenticate callers before the request reaches the container, so a bearer token adds nothing. Set `unsafe_no_auth: true` under `server:` to allow listening beyond loopback with no token. Anyone who can reach the port can then call every tool exposed to the `default` profile, so never use it on a publicly reachable address, and it cannot be combined with `bearer_token` or `agents`. A warning is logged at startup.

Copy [`.env.example`](../.env.example) to `.env` for the token and the logging settings. Clients then send `Authorization: Bearer <token>`. Every push to `main` publishes a new `vMAJOR.MINOR` release; the major comes from the `VERSION` file.

