package domain_test

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/localhostcartel/core-ledger-engine/internal/domain"
)

func TestCurrencyAndMoney(t *testing.T) {
	c, err := domain.ParseCurrency(" usd ")
	if err != nil {
		t.Fatalf("expected valid currency, got %v", err)
	}
	if c != "USD" {
		t.Fatalf("expected USD, got %s", c)
	}

	if _, err := domain.ParseCurrency("US"); !errors.Is(err, domain.ErrInvalidCurrency) {
		t.Fatalf("expected ErrInvalidCurrency, got %v", err)
	}
	if _, err := domain.ParseCurrency("U1D"); !errors.Is(err, domain.ErrInvalidCurrency) {
		t.Fatalf("expected ErrInvalidCurrency, got %v", err)
	}

	if _, err := domain.NewMoney(0, "USD"); !errors.Is(err, domain.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount for zero, got %v", err)
	}
	if _, err := domain.NewMoney(-100, "USD"); !errors.Is(err, domain.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount for negative, got %v", err)
	}

	if _, err := domain.CheckedAdd(math.MaxInt64, 1); !errors.Is(err, domain.ErrAmountOverflow) {
		t.Fatalf("expected ErrAmountOverflow, got %v", err)
	}
	if _, err := domain.CheckedAdd(math.MinInt64, -1); !errors.Is(err, domain.ErrAmountOverflow) {
		t.Fatalf("expected ErrAmountOverflow on underflow, got %v", err)
	}
}

func TestAccountValidateForPosting(t *testing.T) {
	id, err := domain.NewUUID()
	if err != nil {
		t.Fatalf("NewUUID failed: %v", err)
	}

	liabilityAcct := domain.Account{
		ID:            id,
		Name:          "Customer Wallet USD",
		Type:          domain.AccountTypeLiability,
		Currency:      "USD",
		AllowNegative: false,
		BalanceMinor:  5000,
		Status:        domain.AccountStatusActive,
	}

	// Credit on LIABILITY increases normal balance.
	next, err := liabilityAcct.ValidateForPosting("USD", domain.DirectionCredit, 2500)
	if err != nil || next != 7500 {
		t.Fatalf("expected next=7500, got next=%d err=%v", next, err)
	}

	// Debit on LIABILITY decreases normal balance; exceeding balance fails.
	if _, err := liabilityAcct.ValidateForPosting("USD", domain.DirectionDebit, 5001); !errors.Is(err, domain.ErrInsufficientFunds) {
		t.Fatalf("expected ErrInsufficientFunds, got %v", err)
	}

	// Currency mismatch must fail.
	if _, err := liabilityAcct.ValidateForPosting("EUR", domain.DirectionCredit, 100); !errors.Is(err, domain.ErrCurrencyMismatch) {
		t.Fatalf("expected ErrCurrencyMismatch, got %v", err)
	}

	// Frozen and closed accounts must reject postings.
	frozen := liabilityAcct
	frozen.Status = domain.AccountStatusFrozen
	if _, err := frozen.ValidateForPosting("USD", domain.DirectionCredit, 100); !errors.Is(err, domain.ErrAccountFrozen) {
		t.Fatalf("expected ErrAccountFrozen, got %v", err)
	}

	closed := liabilityAcct
	closed.Status = domain.AccountStatusClosed
	if _, err := closed.ValidateForPosting("USD", domain.DirectionCredit, 100); !errors.Is(err, domain.ErrAccountClosed) {
		t.Fatalf("expected ErrAccountClosed, got %v", err)
	}
}

func TestPostTransactionRequestValidate(t *testing.T) {
	acctA, _ := domain.NewUUID()
	acctB, _ := domain.NewUUID()
	fxUSD, _ := domain.NewUUID()
	fxEUR, _ := domain.NewUUID()

	validSingleCurrency := domain.PostTransactionRequest{
		IdempotencyKey: "tx-001",
		Legs: []domain.PostingLeg{
			{AccountID: acctA, Currency: "INR", Direction: domain.DirectionDebit, AmountMinor: 10050},
			{AccountID: acctB, Currency: "INR", Direction: domain.DirectionCredit, AmountMinor: 10050},
		},
	}
	if err := validSingleCurrency.Validate(); err != nil {
		t.Fatalf("expected valid single-currency tx, got %v", err)
	}

	validMultiCurrencyFX := domain.PostTransactionRequest{
		IdempotencyKey: "tx-fx-001",
		Legs: []domain.PostingLeg{
			{AccountID: acctA, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 10000},
			{AccountID: fxUSD, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 10000},
			{AccountID: fxEUR, Currency: "EUR", Direction: domain.DirectionDebit, AmountMinor: 9200},
			{AccountID: acctB, Currency: "EUR", Direction: domain.DirectionCredit, AmountMinor: 9200},
		},
	}
	if err := validMultiCurrencyFX.Validate(); err != nil {
		t.Fatalf("expected valid multi-currency FX tx, got %v", err)
	}

	unbalanced := domain.PostTransactionRequest{
		IdempotencyKey: "tx-bad-001",
		Legs: []domain.PostingLeg{
			{AccountID: acctA, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 10000},
			{AccountID: acctB, Currency: "USD", Direction: domain.DirectionCredit, AmountMinor: 9999},
		},
	}
	if err := unbalanced.Validate(); !errors.Is(err, domain.ErrUnbalancedTransaction) {
		t.Fatalf("expected ErrUnbalancedTransaction, got %v", err)
	}

	singleLeg := domain.PostTransactionRequest{
		IdempotencyKey: "tx-bad-002",
		Legs: []domain.PostingLeg{
			{AccountID: acctA, Currency: "USD", Direction: domain.DirectionDebit, AmountMinor: 100},
		},
	}
	if err := singleLeg.Validate(); !errors.Is(err, domain.ErrInsufficientLegs) {
		t.Fatalf("expected ErrInsufficientLegs, got %v", err)
	}
}

func TestAuditHashChainDeterminismAndTamperDetection(t *testing.T) {
	txID, _ := domain.NewUUID()
	e1ID, _ := domain.NewUUID()
	e2ID, _ := domain.NewUUID()
	acctA, _ := domain.NewUUID()
	acctB, _ := domain.NewUUID()
	now := time.Date(2026, 12, 15, 3, 37, 0, 123456000, time.UTC)

	e1 := domain.LedgerEntry{
		ID:                  e1ID,
		TransactionID:       txID,
		AccountID:           acctA,
		Currency:            "USD",
		Direction:           domain.DirectionDebit,
		AmountMinor:         5000,
		AccountBalanceAfter: 5000,
		SeqNum:              1,
		PrevHash:            domain.GenesisHash,
		CreatedAt:           now,
	}
	e1.EntryHash = domain.ComputeEntryHash(e1)

	if err := domain.VerifyEntryHash(e1, domain.GenesisHash); err != nil {
		t.Fatalf("expected valid e1 hash, got %v", err)
	}

	e2 := domain.LedgerEntry{
		ID:                  e2ID,
		TransactionID:       txID,
		AccountID:           acctB,
		Currency:            "USD",
		Direction:           domain.DirectionCredit,
		AmountMinor:         5000,
		AccountBalanceAfter: 5000,
		SeqNum:              2,
		PrevHash:            e1.EntryHash,
		CreatedAt:           now,
	}
	e2.EntryHash = domain.ComputeEntryHash(e2)

	if err := domain.VerifyEntryHash(e2, e1.EntryHash); err != nil {
		t.Fatalf("expected valid e2 hash, got %v", err)
	}

	// Simulate silent DB tampering of amount_minor.
	tampered := e2
	tampered.AmountMinor = 5001
	if err := domain.VerifyEntryHash(tampered, e1.EntryHash); !errors.Is(err, domain.ErrAuditChainBroken) {
		t.Fatalf("expected ErrAuditChainBroken on tampered entry, got %v", err)
	}
}
