package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/localhostcartel/core-ledger-engine/internal/domain"
	"github.com/localhostcartel/core-ledger-engine/internal/ledger"
)

func TestConcurrent600BidirectionalTransfersZeroDrift(t *testing.T) {
	_, svc := setupTestDB(t)
	ctx := context.Background()

	treasury, err := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Treasury USD", Type: "ASSET", Currency: "USD",
	})
	if err != nil {
		t.Fatalf("create treasury: %v", err)
	}

	const numWallets = 6
	const initialEach = int64(10_000_000)
	wallets := make([]domain.Account, numWallets)
	for i := 0; i < numWallets; i++ {
		w, err := svc.CreateAccount(ctx, ledger.CreateAccountInput{
			Name: fmt.Sprintf("Wallet-%d", i), Type: "LIABILITY", Currency: "USD",
		})
		if err != nil {
			t.Fatalf("create wallet %d: %v", i, err)
		}
		wallets[i] = w

		_, err = svc.PostTransaction(ctx, domain.PostTransactionRequest{
			IdempotencyKey: fmt.Sprintf("seed-wallet-%d", i),
			Legs: []domain.PostingLeg{
				{AccountID: treasury.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: initialEach},
				{AccountID: w.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: initialEach},
			},
		})
		if err != nil {
			t.Fatalf("fund wallet %d: %v", i, err)
		}
	}

	const totalTransfers = 600
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	var errCount atomic.Int64
	var firstErr atomic.Value

	start := time.Now()
	for i := 0; i < totalTransfers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate

			// Deliberately create bidirectional contention (A->B and B->A concurrently).
			from := wallets[idx%numWallets]
			to := wallets[(idx+1)%numWallets]
			if idx%2 == 1 {
				from, to = to, from
			}

			amount := int64(100 + (idx % 500))
			_, err := svc.PostTransaction(ctx, domain.PostTransactionRequest{
				IdempotencyKey: fmt.Sprintf("conc-xfer-%d", idx),
				Legs: []domain.PostingLeg{
					{AccountID: from.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: amount},
					{AccountID: to.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: amount},
				},
			})
			if err != nil {
				errCount.Add(1)
				firstErr.CompareAndSwap(nil, err)
			}
		}(i)
	}

	close(startGate)
	wg.Wait()
	elapsed := time.Since(start)

	if errCount.Load() > 0 {
		t.Fatalf("expected 0 errors in 600 concurrent transfers, got %d (first=%v)", errCount.Load(), firstErr.Load())
	}

	// Verify exact conservation of money & zero balance drift per wallet.
	var totalWalletBalance int64
	for _, w := range wallets {
		bal, err := svc.GetAccountBalance(ctx, w.ID)
		if err != nil {
			t.Fatalf("get balance %s: %v", w.ID, err)
		}
		if bal.BalanceDriftMinor != 0 {
			t.Fatalf("wallet %s has non-zero balance drift: %d", w.ID, bal.BalanceDriftMinor)
		}
		totalWalletBalance += bal.DerivedBalanceMinor
	}
	expectedTotal := int64(numWallets) * initialEach
	if totalWalletBalance != expectedTotal {
		t.Fatalf("conservation violated: got sum=%d, want=%d", totalWalletBalance, expectedTotal)
	}

	treasuryBal, err := svc.GetAccountBalance(ctx, treasury.ID)
	if err != nil {
		t.Fatalf("get treasury balance: %v", err)
	}
	if treasuryBal.DerivedBalanceMinor != expectedTotal || treasuryBal.BalanceDriftMinor != 0 {
		t.Fatalf("treasury drift or mismatch: %+v", treasuryBal)
	}

	report, err := svc.VerifyAuditChain(ctx)
	if err != nil {
		t.Fatalf("verify audit chain: %v", err)
	}
	expectedEntries := int64((numWallets + totalTransfers) * 2)
	if !report.Valid || report.EntriesChecked != expectedEntries {
		t.Fatalf("audit verification failed: %+v (want entries=%d)", report, expectedEntries)
	}

	t.Logf("600 concurrent bidirectional transfers completed in %s (%.1f tx/s), 0 deadlocks, 0 drift, %d chained entries verified",
		elapsed, float64(totalTransfers)/elapsed.Seconds(), report.EntriesChecked)
}

func TestConcurrentOverdraftRaceCondition(t *testing.T) {
	_, svc := setupTestDB(t)
	ctx := context.Background()

	treasury, _ := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Treasury", Type: "ASSET", Currency: "USD",
	})
	alice, _ := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Alice", Type: "LIABILITY", Currency: "USD",
	})
	bob, _ := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Bob", Type: "LIABILITY", Currency: "USD",
	})

	// Alice starts with exactly 1000 minor units ($10.00).
	_, err := svc.PostTransaction(ctx, domain.PostTransactionRequest{
		IdempotencyKey: "overdraft-seed",
		Legs: []domain.PostingLeg{
			{AccountID: treasury.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 1000},
			{AccountID: alice.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 1000},
		},
	})
	if err != nil {
		t.Fatalf("seed alice: %v", err)
	}

	// 50 goroutines simultaneously try to debit 100 minor units -> exactly 10 must succeed, 40 must fail.
	const attempts = 50
	gate := make(chan struct{})
	var wg sync.WaitGroup
	var succeeded, overdrafts, unexpectedErrs atomic.Int64

	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-gate
			_, err := svc.PostTransaction(ctx, domain.PostTransactionRequest{
				IdempotencyKey: fmt.Sprintf("race-debit-%d", idx),
				Legs: []domain.PostingLeg{
					{AccountID: alice.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 100},
					{AccountID: bob.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 100},
				},
			})
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, domain.ErrInsufficientFunds):
				overdrafts.Add(1)
			default:
				unexpectedErrs.Add(1)
			}
		}(i)
	}

	close(gate)
	wg.Wait()

	if unexpectedErrs.Load() != 0 {
		t.Fatalf("unexpected errors: %d", unexpectedErrs.Load())
	}
	if succeeded.Load() != 10 || overdrafts.Load() != 40 {
		t.Fatalf("expected 10 succeeded / 40 overdrafts, got succeeded=%d overdrafts=%d",
			succeeded.Load(), overdrafts.Load())
	}

	aliceBal, _ := svc.GetAccountBalance(ctx, alice.ID)
	bobBal, _ := svc.GetAccountBalance(ctx, bob.ID)
	if aliceBal.DerivedBalanceMinor != 0 || bobBal.DerivedBalanceMinor != 1000 {
		t.Fatalf("unexpected final balances: alice=%d bob=%d", aliceBal.DerivedBalanceMinor, bobBal.DerivedBalanceMinor)
	}
}

func TestConcurrentIdempotencyDeduplicationRace(t *testing.T) {
	_, svc := setupTestDB(t)
	ctx := context.Background()

	treasury, _ := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Treasury", Type: "ASSET", Currency: "USD",
	})
	alice, _ := svc.CreateAccount(ctx, ledger.CreateAccountInput{
		Name: "Alice", Type: "LIABILITY", Currency: "USD",
	})

	const racers = 50
	gate := make(chan struct{})
	var wg sync.WaitGroup
	txIDs := make([]string, racers)
	var createdCount, replayedCount, errCount atomic.Int64

	req := domain.PostTransactionRequest{
		IdempotencyKey: "concurrent-same-key-001",
		Legs: []domain.PostingLeg{
			{AccountID: treasury.ID, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 2500},
			{AccountID: alice.ID, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 2500},
		},
	}

	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-gate
			res, err := svc.PostTransaction(ctx, req)
			if err != nil {
				errCount.Add(1)
				return
			}
			txIDs[idx] = res.Transaction.ID
			if res.Replayed {
				replayedCount.Add(1)
			} else {
				createdCount.Add(1)
			}
		}(i)
	}

	close(gate)
	wg.Wait()

	if errCount.Load() != 0 {
		t.Fatalf("expected 0 errors, got %d", errCount.Load())
	}
	if createdCount.Load() != 1 || replayedCount.Load() != racers-1 {
		t.Fatalf("expected 1 created and %d replayed, got created=%d replayed=%d",
			racers-1, createdCount.Load(), replayedCount.Load())
	}
	for i := 1; i < racers; i++ {
		if txIDs[i] != txIDs[0] {
			t.Fatalf("mismatched transaction ID across idempotent racers: %s vs %s", txIDs[i], txIDs[0])
		}
	}

	aliceBal, _ := svc.GetAccountBalance(ctx, alice.ID)
	if aliceBal.DerivedBalanceMinor != 2500 {
		t.Fatalf("expected Alice balance 2500 (posted once), got %d", aliceBal.DerivedBalanceMinor)
	}
}
