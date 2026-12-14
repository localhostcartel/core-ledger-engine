-- 000001_init_ledger_schema.down.sql

BEGIN;

DROP TRIGGER IF EXISTS trg_journal_transactions_has_entries ON journal_transactions;
DROP FUNCTION IF EXISTS enforce_transaction_has_entries();

DROP TRIGGER IF EXISTS trg_ledger_entries_balanced ON ledger_entries;
DROP FUNCTION IF EXISTS enforce_balanced_transaction();

DROP TRIGGER IF EXISTS trg_ledger_entries_immutable ON ledger_entries;
DROP TRIGGER IF EXISTS trg_journal_transactions_immutable ON journal_transactions;
DROP FUNCTION IF EXISTS prevent_ledger_mutation();

DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS ledger_entries;
DROP TABLE IF EXISTS audit_chain_head;
DROP TABLE IF EXISTS journal_transactions;
DROP TABLE IF EXISTS accounts;

COMMIT;
