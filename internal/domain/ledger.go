package domain

import (
	"fmt"
	"strings"
	"time"
)

// Direction indicates whether a ledger entry is a DEBIT or CREDIT.
type Direction string

const (
	DirectionDebit  Direction = "DEBIT"
	DirectionCredit Direction = "CREDIT"
)

// ParseDirection validates and normalizes an entry Direction.
func ParseDirection(raw string) (Direction, error) {
	d := Direction(strings.ToUpper(strings.TrimSpace(raw)))
	if !d.IsValid() {
		return "", fmt.Errorf("%w: %q", ErrInvalidDirection, raw)
	}
	return d, nil
}

// IsValid reports whether Direction is DEBIT or CREDIT.
func (d Direction) IsValid() bool {
	return d == DirectionDebit || d == DirectionCredit
}

// JournalTransaction represents an immutable, balanced multi-leg accounting event.
type JournalTransaction struct {
	ID             string            `json:"id"`
	IdempotencyKey string            `json:"idempotency_key"`
	Reference      string            `json:"reference,omitempty"`
	Description    string            `json:"description,omitempty"`
	Status         string            `json:"status"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	PostedAt       time.Time         `json:"posted_at"`
	Entries        []LedgerEntry     `json:"entries,omitempty"`
}

// LedgerEntry represents a single immutable, hash-chained debit or credit leg.
type LedgerEntry struct {
	ID                  string    `json:"id"`
	TransactionID       string    `json:"transaction_id"`
	AccountID           string    `json:"account_id"`
	Currency            Currency  `json:"currency"`
	Direction           Direction `json:"direction"`
	AmountMinor         int64     `json:"amount_minor"`
	AccountBalanceAfter int64     `json:"account_balance_after"`
	SeqNum              int64     `json:"seq_num"`
	PrevHash            string    `json:"prev_hash"`
	EntryHash           string    `json:"entry_hash"`
	CreatedAt           time.Time `json:"created_at"`
}

// PostingLeg represents one proposed leg of a double-entry transaction before persistence.
type PostingLeg struct {
	AccountID   string    `json:"account_id"`
	Currency    Currency  `json:"currency"`
	Direction   Direction `json:"direction"`
	AmountMinor int64     `json:"amount_minor"`
}

// PostTransactionRequest defines a balanced multi-leg (single or multi-currency) journal posting.
type PostTransactionRequest struct {
	IdempotencyKey string            `json:"idempotency_key"`
	Reference      string            `json:"reference,omitempty"`
	Description    string            `json:"description,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	Legs           []PostingLeg      `json:"legs"`
}

// Validate enforces all domain-level double-entry invariants before touching the database:
// - non-empty idempotency key
// - at least two legs
// - valid UUIDs, ISO-4217 currencies, directions, and strictly positive integer amounts
// - per-currency SUM(DEBIT) - SUM(CREDIT) == 0 without int64 overflow.
func (r PostTransactionRequest) Validate() error {
	if strings.TrimSpace(r.IdempotencyKey) == "" {
		return ErrMissingIdempotencyKey
	}
	if len(r.Legs) < 2 {
		return ErrInsufficientLegs
	}

	netByCurrency := make(map[Currency]int64)
	for i, leg := range r.Legs {
		if err := ValidateUUID(leg.AccountID); err != nil {
			return fmt.Errorf("leg[%d]: %w", i, err)
		}
		if !leg.Currency.IsValid() {
			return fmt.Errorf("leg[%d]: %w", i, ErrInvalidCurrency)
		}
		if !leg.Direction.IsValid() {
			return fmt.Errorf("leg[%d]: %w", i, ErrInvalidDirection)
		}
		if leg.AmountMinor <= 0 {
			return fmt.Errorf("leg[%d]: %w", i, ErrInvalidAmount)
		}

		signed := leg.AmountMinor
		if leg.Direction == DirectionCredit {
			signed = -leg.AmountMinor
		}
		updated, err := CheckedAdd(netByCurrency[leg.Currency], signed)
		if err != nil {
			return fmt.Errorf("leg[%d]: %w", i, err)
		}
		netByCurrency[leg.Currency] = updated
	}

	for cur, net := range netByCurrency {
		if net != 0 {
			return fmt.Errorf("%w: currency %s net=%d", ErrUnbalancedTransaction, cur, net)
		}
	}

	return nil
}
