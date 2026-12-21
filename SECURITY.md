# Security Policy

## Supported Versions

Only the latest `v1.x` release is supported with security updates. Releases are built automatically from `main` with signed build provenance (`actions/attest`) and scanned with `govulncheck` and VirusTotal.

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for security vulnerabilities.

Instead, report vulnerabilities privately using [GitHub Security Advisories](https://github.com/aaronburt/rest-to-mcp/security/advisories/new). Include:

- A description of the vulnerability and its impact.
- Steps to reproduce or a minimal config/request demonstrating the issue.
- Any suggested fix or mitigation, if known.

You can expect an acknowledgment within 7 days and updates as a fix is prepared and released.

## Verifying Releases

Release binaries and container images carry signed GitHub Actions build provenance:

```sh
gh attestation verify resttomcp-linux-amd64 -R aaronburt/rest-to-mcp
gh attestation verify oci://ghcr.io/aaronburt/rest-to-mcp:latest -R aaronburt/rest-to-mcp
```
