# Serverless and encrypted config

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

