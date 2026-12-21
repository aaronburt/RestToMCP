# Authentication and profiles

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

