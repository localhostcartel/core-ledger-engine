package domain

import (
	"fmt"
	"strings"
	"time"
)

// AccountType defines the five standard double-entry accounting classifications.
type AccountType string

const (
	AccountTypeAsset     AccountType = "ASSET"
	AccountTypeLiability AccountType = "LIABILITY"
	AccountTypeEquity    AccountType = "EQUITY"
	AccountTypeRevenue   AccountType = "REVENUE"
	AccountTypeExpense   AccountType = "EXPENSE"
)

// ParseAccountType validates and normalizes an AccountType string.
func ParseAccountType(raw string) (AccountType, error) {
	t := AccountType(strings.ToUpper(strings.TrimSpace(raw)))
	switch t {
	case AccountTypeAsset, AccountTypeLiability, AccountTypeEquity, AccountTypeRevenue, AccountTypeExpense:
		return t, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidAccountType, raw)
	}
}

// NormalBalance returns the natural normal-balance direction (DEBIT for ASSET/EXPENSE, CREDIT otherwise).
func (t AccountType) NormalBalance() Direction {
	switch t {
	case AccountTypeAsset, AccountTypeExpense:
		return DirectionDebit
	default:
		return DirectionCredit
	}
}

// SignedDelta converts an entry direction and positive minor-unit amount into a signed balance delta
// relative to the account's normal balance.
func (t AccountType) SignedDelta(dir Direction, amountMinor int64) (int64, error) {
	if amountMinor <= 0 {
		return 0, ErrInvalidAmount
	}
	if !dir.IsValid() {
		return 0, ErrInvalidDirection
	}
	if dir == t.NormalBalance() {
		return amountMinor, nil
	}
	return -amountMinor, nil
}

// AccountStatus represents the operational lifecycle state of an account.
type AccountStatus string

const (
	AccountStatusActive AccountStatus = "ACTIVE"
	AccountStatusFrozen AccountStatus = "FROZEN"
	AccountStatusClosed AccountStatus = "CLOSED"
)

// ParseAccountStatus validates and normalizes an AccountStatus string.
func ParseAccountStatus(raw string) (AccountStatus, error) {
	s := AccountStatus(strings.ToUpper(strings.TrimSpace(raw)))
	switch s {
	case AccountStatusActive, AccountStatusFrozen, AccountStatusClosed:
		return s, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidAccountStatus, raw)
	}
}

// Account represents a single-currency ledger account backed by PostgreSQL row-level locking.
type Account struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Type          AccountType       `json:"account_type"`
	Currency      Currency          `json:"currency"`
	AllowNegative bool              `json:"allow_negative"`
	BalanceMinor  int64             `json:"balance_minor"`
	Version       int64             `json:"version"`
	Status        AccountStatus     `json:"status"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
}

// ValidateForPosting checks whether the account can accept a ledger entry with the given currency and direction/amount.
func (a Account) ValidateForPosting(currency Currency, dir Direction, amountMinor int64) (int64, error) {
	switch a.Status {
	case AccountStatusActive:
	case AccountStatusFrozen:
		return 0, fmt.Errorf("%w: %s", ErrAccountFrozen, a.ID)
	case AccountStatusClosed:
		return 0, fmt.Errorf("%w: %s", ErrAccountClosed, a.ID)
	default:
		return 0, fmt.Errorf("%w: %s", ErrInvalidAccountStatus, a.Status)
	}

	if a.Currency != currency {
		return 0, fmt.Errorf("%w: account %s is %s, entry is %s", ErrCurrencyMismatch, a.ID, a.Currency, currency)
	}

	delta, err := a.Type.SignedDelta(dir, amountMinor)
	if err != nil {
		return 0, err
	}

	nextBalance, err := CheckedAdd(a.BalanceMinor, delta)
	if err != nil {
		return 0, err
	}

	if !a.AllowNegative && nextBalance < 0 {
		return 0, fmt.Errorf("%w: account %s balance %d cannot absorb delta %d", ErrInsufficientFunds, a.ID, a.BalanceMinor, delta)
	}

	return nextBalance, nil
}
