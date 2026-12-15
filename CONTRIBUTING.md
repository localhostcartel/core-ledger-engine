# Contributing to `core-ledger-engine`

Thank you for contributing! All changes must preserve the core FinTech accounting and concurrency invariants of the engine.

## Engineering Invariants

1. **No Floats for Money:** Represent all monetary quantities strictly as 64-bit integer minor units (`int64` / `BIGINT`).
2. **Strict Double-Entry Balance:** Every transaction must satisfy `SUM(DEBIT) - SUM(CREDIT) = 0` per currency at both the domain validation layer and PostgreSQL commit triggers.
3. **Append-Only Ledger:** Never add `UPDATE` or `DELETE` paths for `journal_transactions` or `ledger_entries`.
4. **Deadlock-Free Locking:** Lock accounts only in ascending sorted UUID order (`SELECT ... FOR UPDATE`).
5. **Zero Secrets in Commits:** Never commit `.env`, credentials, private keys, or personal data.

## Local Development Workflow

```bash
cp .env.example .env
make up
make migrate-up
make vet
make test
```

## Pull Request Checklist

- [ ] `go vet ./...` passes with zero warnings.
- [ ] `go test -p 1 -race -v -count=1 ./...` passes including the 600-transfer concurrency test.
- [ ] New API or domain errors map cleanly in `internal/api/errors.go` without leaking internal SQL/DSN details.
- [ ] Database schema changes include both `.up.sql` and `.down.sql` migrations.
