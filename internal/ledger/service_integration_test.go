package ledger_test

import (
	"bufio"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/localhostcartel/core-ledger-engine/internal/domain"
	"github.com/localhostcartel/core-ledger-engine/internal/ledger"
	"github.com/localhostcartel/core-ledger-engine/internal/storage/postgres"
)

func setupTestDB(t *testing.T) (*pgxpool.Pool, *ledger.Service) {
	t.Helper()

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = readEnvFile("../../.env", "DATABASE_URL")
	}
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping Postgres integration tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	// Serialize DB-mutating integration test packages against each other when go test runs packages in parallel.
	lockConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire test lock conn: %v", err)
	}
	if _, err := lockConn.Exec(ctx, `SELECT pg_advisory_lock(842910)`); err != nil {
		lockConn.Release()
		t.Fatalf("acquire pg_advisory_lock: %v", err)
	}
	t.Cleanup(func() {
		unlockCtx, uCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer uCancel()
		_, _ = lockConn.Exec(unlockCtx, `SELECT pg_advisory_unlock(842910)`)
		lockConn.Release()
	})

	resetLedgerTables(t, ctx, pool)
	return pool, ledger.NewService(pool, 24*time.Hour)
}

func resetLedgerTables(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(ctx, `
		TRUNCATE TABLE idempotency_keys, ledger_entries, journal_transactions, accounts CASCADE;
		UPDATE audit_chain_head
		SET last_seq = 0,
		    last_hash = '0000000000000000000000000000000000000000000000000000000000000000',
		    updated_at = NOW()
		WHERE singleton_id = 1;
	`)
	if err != nil {
		t.Fatalf("reset ledger tables: %v", err)
	}
}

func readEnvFile(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func TestDoubleEntryPostingBalanceDerivationAndIdempotency(t *testing.T) {
	_, svc := setupTestDB(t)
	ctx := context.Background()

	// Create Treasury (ASSET) and two Customer Wallets (LIABILITY) in USD.
	treasury, err := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Platform Treasury USD", Type: "ASSET", Currency: "USD",
	})
	if err != nil {
		t.Fatalf("create treasury: %v", err)
	}
	alice, err := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Alice Wallet USD", Type: "LIABILITY", Currency: "USD",
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Bob Wallet USD", Type: "LIABILITY", Currency: "USD",
	})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	// Fund Alice via double-entry: Debit Treasury +10000, Credit Alice +10000.
	fundReq := domain.PostTransactionRequest{
		IdempotencyKey: "fund-alice-001",
		Reference:      "DEP-1001",
		Description:    "Initial USD deposit",
		Legs: []domain.PostingLeg{
			{AccountID: treasury.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 10000},
			{AccountID: alice.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 10000},
		},
	}
	res1, err := svc.PostTransaction(ctx, fundReq)
	if err != nil {
		t.Fatalf("post funding tx: %v", err)
	}
	if res1.Replayed {
		t.Fatalf("expected Replayed=false on first post")
	}

	// Replay with exact same idempotency key and payload -> must NOT double-post.
	resReplay, err := svc.PostTransaction(ctx, fundReq)
	if err != nil {
		t.Fatalf("replay funding tx: %v", err)
	}
	if !resReplay.Replayed || resReplay.Transaction.ID != res1.Transaction.ID {
		t.Fatalf("expected idempotent replay of tx %s, got replayed=%v id=%s",
			res1.Transaction.ID, resReplay.Replayed, resReplay.Transaction.ID)
	}

	// Reuse same idempotency key with DIFFERENT amount -> must fail with ErrIdempotencyConflict.
	conflictReq := fundReq
	conflictReq.Legs = []domain.PostingLeg{
		{AccountID: treasury.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 9999},
		{AccountID: alice.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 9999},
	}
	if _, err := svc.PostTransaction(ctx, conflictReq); !errors.Is(err, domain.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}

	// Transfer $35.50 (3550 cents) from Alice to Bob (Debit Alice, Credit Bob).
	_, err = svc.PostTransaction(ctx, domain.PostTransactionRequest{
		IdempotencyKey: "xfer-alice-bob-001",
		Reference:      "P2P-2001",
		Legs: []domain.PostingLeg{
			{AccountID: alice.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 3550},
			{AccountID: bob.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 3550},
		},
	})
	if err != nil {
		t.Fatalf("post transfer: %v", err)
	}

	// Verify derived balances & zero drift.
	aliceBal, err := svc.GetAccountBalance(ctx, alice.ID)
	if err != nil {
		t.Fatalf("get alice balance: %v", err)
	}
	if aliceBal.Account.BalanceMinor != 6450 || aliceBal.DerivedBalanceMinor != 6450 || aliceBal.BalanceDriftMinor != 0 {
		t.Fatalf("unexpected alice balance: %+v", aliceBal)
	}

	bobBal, err := svc.GetAccountBalance(ctx, bob.ID)
	if err != nil {
		t.Fatalf("get bob balance: %v", err)
	}
	if bobBal.Account.BalanceMinor != 3550 || bobBal.DerivedBalanceMinor != 3550 || bobBal.BalanceDriftMinor != 0 {
		t.Fatalf("unexpected bob balance: %+v", bobBal)
	}

	// Overdraft attempt on Alice ($64.51) must fail.
	_, err = svc.PostTransaction(ctx, domain.PostTransactionRequest{
		IdempotencyKey: "xfer-overdraft-001",
		Legs: []domain.PostingLeg{
			{AccountID: alice.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 6451},
			{AccountID: bob.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 6451},
		},
	})
	if !errors.Is(err, domain.ErrInsufficientFunds) {
		t.Fatalf("expected ErrInsufficientFunds, got %v", err)
	}

	// Audit chain must pass full SHA-256 verification.
	report, err := svc.VerifyAuditChain(ctx)
	if err != nil {
		t.Fatalf("verify audit chain: %v", err)
	}
	if !report.Valid || report.EntriesChecked != 4 || report.LastSeq != 4 {
		t.Fatalf("unexpected audit verification report: %+v", report)
	}
}

func TestMultiCurrencyFXAndDatabaseImmutabilityTriggers(t *testing.T) {
	pool, svc := setupTestDB(t)
	ctx := context.Background()

	aliceUSD, _ := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Alice USD", Type: "LIABILITY", Currency: "USD", AllowNegative: true,
	})
	fxUSD, _ := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "FX Clearing USD", Type: "ASSET", Currency: "USD", AllowNegative: true,
	})
	fxINR, _ := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "FX Clearing INR", Type: "ASSET", Currency: "INR", AllowNegative: true,
	})
	bobINR, _ := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Bob INR", Type: "LIABILITY", Currency: "INR",
	})

	// Multi-currency 4-leg FX posting: 100.00 USD -> 8,450.00 INR.
	res, err := svc.PostTransaction(ctx, domain.PostTransactionRequest{
		IdempotencyKey: "fx-usd-inr-001",
		Reference:      "FX-9001",
		Legs: []domain.PostingLeg{
			{AccountID: aliceUSD.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 10000},
			{AccountID: fxUSD.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 10000},
			{AccountID: fxINR.ID, Currency: "INR", Direction: domain.DirectionDebit, AmountMinor: 845000},
			{AccountID: bobINR.ID, Currency: "INR", Direction: domain.DirectionCredit, AmountMinor: 845000},
		},
	})
	if err != nil {
		t.Fatalf("post multi-currency fx tx: %v", err)
	}
	if len(res.Transaction.Entries) != 4 {
		t.Fatalf("expected 4 ledger entries, got %d", len(res.Transaction.Entries))
	}

	// Verify DB immutability trigger rejects UPDATE and DELETE on ledger_entries.
	if _, err := pool.Exec(ctx, `UPDATE ledger_entries SET amount_minor = 1 WHERE id = $1`, res.Transaction.Entries[0].ID); err == nil {
		t.Fatal("expected immutability trigger to reject UPDATE on ledger_entries")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM ledger_entries WHERE id = $1`, res.Transaction.Entries[0].ID); err == nil {
		t.Fatal("expected immutability trigger to reject DELETE on ledger_entries")
	}

	// Verify deferred balance trigger aborts raw unbalanced inserts at COMMIT.
	rawTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin raw tx: %v", err)
	}
	badTxID, _ := domain.NewUUID()
	e1ID, _ := domain.NewUUID()
	e2ID, _ := domain.NewUUID()
	_, err = rawTx.Exec(ctx, `INSERT INTO journal_transactions (id, idempotency_key) VALUES ($1, 'raw-bad-1')`, badTxID)
	if err != nil {
		t.Fatalf("insert raw journal_tx: %v", err)
	}
	_, err = rawTx.Exec(ctx, `
		INSERT INTO ledger_entries (id, transaction_id, account_id, currency, direction, amount_minor, account_balance_after, seq_num, prev_hash, entry_hash)
		VALUES
		($1, $3, $4, 'USD', 'DEBIT', 500, 0, 999, repeat('a', 64), repeat('b', 64)),
		($2, $3, $5, 'USD', 'CREDIT', 499, 0, 1000, repeat('b', 64), repeat('c', 64))
	`, e1ID, e2ID, badTxID, aliceUSD.ID, fxUSD.ID)
	if err != nil {
		t.Fatalf("insert raw unbalanced entries: %v", err)
	}
	if err := rawTx.Commit(ctx); err == nil {
		t.Fatal("expected deferred balance trigger to abort unbalanced COMMIT")
	}
	_ = rawTx.Rollback(ctx)

	report, err := svc.VerifyAuditChain(ctx)
	if err != nil || !report.Valid {
		t.Fatalf("expected valid audit chain after aborted raw tx, got report=%+v err=%v", report, err)
	}
}
