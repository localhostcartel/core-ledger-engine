# Security Policy

## Supported Versions

Security fixes are applied to the `main` branch.

| Version / Branch | Supported |
| --- | --- |
| `main` | Yes |

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for security vulnerabilities, ledger invariant bypasses, or cryptographic audit chain issues.

Instead, report vulnerabilities privately via GitHub's **Private Vulnerability Reporting** ("Security" -> "Advisories" -> "Report a vulnerability" on this repository). Please include:

- A clear description of the issue and affected component (`internal/domain`, `internal/ledger`, `internal/api`, or `migrations/`).
- Minimal reproduction steps or proof-of-concept test case.
- Any potential impact on double-entry invariants, concurrency safety, idempotency, or data confidentiality.

## Security & Data-Leak Controls

- **Zero Hardcoded Secrets:** All database credentials and runtime secrets must be supplied via environment variables (`DATABASE_URL`, `.env` is strictly gitignored).
- **Redacted Error Handling:** Connection string parsing errors are sanitized so `DATABASE_URL` credentials are never logged. Internal SQL/runtime errors are mapped to generic `500 INTERNAL_ERROR` JSON envelopes.
- **No-Cache Financial Responses:** API responses set `Cache-Control: no-store`, `Pragma: no-cache`, `X-Content-Type-Options: nosniff`, and `X-Frame-Options: DENY`.
- **Tamper-Evident Ledger:** `journal_transactions` and `ledger_entries` enforce `BEFORE UPDATE OR DELETE` immutability triggers and SHA-256 hash chaining.
