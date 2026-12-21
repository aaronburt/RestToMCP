# Verifying a download

Binaries and the image are built by GitHub Actions from this repo and carry signed [build provenance](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations). Check them with the [GitHub CLI](https://cli.github.com/):

```sh
gh attestation verify resttomcp-linux-amd64 -R aaronburt/rest-to-mcp
gh attestation verify oci://ghcr.io/aaronburt/rest-to-mcp:latest -R aaronburt/rest-to-mcp
```

Each release also has a `SHA256SUMS` file (`sha256sum -c SHA256SUMS --ignore-missing`).

> **Antivirus false positive (known issue).** Microsoft Defender's machine-learning engine sometimes flags a release binary as `Trojan:Script/Wacatac.*!ml`, and which one varies from release to release. This is a false positive: `!ml` is a cloud model's guess about new, unsigned programs, not a signature match, and no other engine on VirusTotal flags the files (each release links its scan). The attestation above shows GitHub built it from this source. If Defender blocks a file, verify it as above, then allow it or build from source with `go build ./cmd/resttomcp`.

