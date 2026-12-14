package domain

import "errors"

var (
	ErrInvalidUUID            = errors.New("invalid UUID format")
	ErrInvalidCurrency        = errors.New("invalid ISO-4217 currency code")
	ErrInvalidAmount          = errors.New("amount must be a positive integer in minor units")
	ErrAmountOverflow         = errors.New("integer amount arithmetic overflow")
	ErrInvalidAccountType     = errors.New("invalid account type")
	ErrInvalidAccountStatus   = errors.New("invalid account status")
	ErrInvalidAccountName     = errors.New("account name must not be empty")
	ErrAccountNotFound        = errors.New("account not found")
	ErrAccountFrozen          = errors.New("account is frozen")
	ErrAccountClosed          = errors.New("account is closed")
	ErrInsufficientFunds      = errors.New("insufficient account balance")
	ErrCurrencyMismatch       = errors.New("entry currency does not match account currency")
	ErrInvalidDirection       = errors.New("entry direction must be DEBIT or CREDIT")
	ErrInsufficientLegs       = errors.New("transaction requires at least two ledger legs")
	ErrUnbalancedTransaction  = errors.New("transaction debits do not equal credits per currency")
	ErrMissingIdempotencyKey  = errors.New("idempotency key is required")
	ErrIdempotencyConflict    = errors.New("idempotency key reused with a different request payload")
	ErrIdempotencyInProgress  = errors.New("request with this idempotency key is currently in progress")
	ErrAuditChainBroken       = errors.New("audit hash chain verification failed")
)
