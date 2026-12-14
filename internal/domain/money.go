package domain

import "math"

// Money represents an exact, immutable monetary value in 64-bit integer minor units (e.g., cents, paise).
type Money struct {
	AmountMinor int64    `json:"amount_minor"`
	Currency    Currency `json:"currency"`
}

// NewMoney constructs a validated Money value with strictly positive minor-unit amount.
func NewMoney(amountMinor int64, currency Currency) (Money, error) {
	if amountMinor <= 0 {
		return Money{}, ErrInvalidAmount
	}
	if !currency.IsValid() {
		return Money{}, ErrInvalidCurrency
	}
	return Money{
		AmountMinor: amountMinor,
		Currency:    currency,
	}, nil
}

// CheckedAdd adds delta to base and returns ErrAmountOverflow on int64 overflow or underflow.
func CheckedAdd(base, delta int64) (int64, error) {
	if delta > 0 && base > math.MaxInt64-delta {
		return 0, ErrAmountOverflow
	}
	if delta < 0 && base < math.MinInt64-delta {
		return 0, ErrAmountOverflow
	}
	return base + delta, nil
}
