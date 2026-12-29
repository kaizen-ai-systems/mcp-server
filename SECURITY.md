# Security Policy

The Kaizen security policy is at <https://www.kaizenaisystems.com/security>.
This file covers the Kaizen MCP server.

## Supported versions

| Version | Supported |
| --- | --- |
| Latest published `v0.x` release | Yes |
| Older releases | No. Upgrade to the latest release. |

## Report a vulnerability

Email [security@kaizenaisystems.com](mailto:security@kaizenaisystems.com). Do
not open a public GitHub issue for a suspected vulnerability.

- Report immediately if regulated data was submitted or exposed.
- Report unauthorized use of an API key promptly, and revoke the key.
- Include the server version, the steps to reproduce and the impact.
- Do not include live API keys, tenant tokens or customer rows. Use
  placeholders and synthetic data.

## Credentials

The server reads one credential from `KAIZEN_API_KEY`. The credential decides
which tools the server offers:

- **Owner API key:** the full tool catalog for your account. Use it only in a
  trusted client.
- **Tenant token (`kzt_v1.`):** short-lived and bound to one source and one
  tenant. The server offers only `akuma.query_interactive` and
  `akuma.verify_tenant_sql`. Use it for customer sessions.
- **Mint-only key (`kz_mint_`):** no tools. It can mint a token for any tenant
  on your account, so keep it on your backend.

Never commit a credential or give a customer session an owner or mint-only key.

## Image provenance

Images published to `ghcr.io/kaizen-ai-systems/mcp-server` have a signed SLSA
build provenance attestation. To verify the image you run, replace `VERSION`
with its version:

```bash
gh attestation verify oci://ghcr.io/kaizen-ai-systems/mcp-server:VERSION --repo kaizen-ai-systems/mcp-server
```
