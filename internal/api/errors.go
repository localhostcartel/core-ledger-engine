package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/localhostcartel/core-ledger-engine/internal/domain"
)

// ErrorResponse is the canonical structured error envelope returned by all endpoints.
type ErrorResponse struct {
	Code         string `json:"code"`
	Message      string `json:"message"`
	RequestID    string `json:"request_id,omitempty"`
	TimestampUTC string `json:"timestamp_utc"`
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	writeJSON(w, status, ErrorResponse{
		Code:         code,
		Message:      msg,
		RequestID:    middleware.GetReqID(r.Context()),
		TimestampUTC: time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func handleDomainError(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	status, code, msg := mapDomainError(err)
	if status >= 500 && logger != nil {
		logger.Error("internal ledger error",
			"request_id", middleware.GetReqID(r.Context()),
			"error", err,
		)
	}
	writeError(w, r, status, code, msg)
}

func mapDomainError(err error) (int, string, string) {
	switch {
	case errors.Is(err, domain.ErrInvalidUUID):
		return http.StatusBadRequest, "INVALID_UUID", err.Error()
	case errors.Is(err, domain.ErrInvalidCurrency):
		return http.StatusBadRequest, "INVALID_CURRENCY", err.Error()
	case errors.Is(err, domain.ErrInvalidAmount):
		return http.StatusBadRequest, "INVALID_AMOUNT", err.Error()
	case errors.Is(err, domain.ErrInvalidAccountType):
		return http.StatusBadRequest, "INVALID_ACCOUNT_TYPE", err.Error()
	case errors.Is(err, domain.ErrInvalidAccountStatus):
		return http.StatusBadRequest, "INVALID_ACCOUNT_STATUS", err.Error()
	case errors.Is(err, domain.ErrInvalidAccountName):
		return http.StatusBadRequest, "INVALID_ACCOUNT_NAME", err.Error()
	case errors.Is(err, domain.ErrInvalidDirection):
		return http.StatusBadRequest, "INVALID_DIRECTION", err.Error()
	case errors.Is(err, domain.ErrMissingIdempotencyKey):
		return http.StatusBadRequest, "MISSING_IDEMPOTENCY_KEY", err.Error()
	case errors.Is(err, domain.ErrAccountNotFound):
		return http.StatusNotFound, "ACCOUNT_NOT_FOUND", err.Error()
	case errors.Is(err, domain.ErrInsufficientLegs):
		return http.StatusUnprocessableEntity, "INSUFFICIENT_LEGS", err.Error()
	case errors.Is(err, domain.ErrUnbalancedTransaction):
		return http.StatusUnprocessableEntity, "UNBALANCED_TRANSACTION", err.Error()
	case errors.Is(err, domain.ErrCurrencyMismatch):
		return http.StatusUnprocessableEntity, "CURRENCY_MISMATCH", err.Error()
	case errors.Is(err, domain.ErrInsufficientFunds):
		return http.StatusUnprocessableEntity, "INSUFFICIENT_FUNDS", err.Error()
	case errors.Is(err, domain.ErrAmountOverflow):
		return http.StatusUnprocessableEntity, "AMOUNT_OVERFLOW", err.Error()
	case errors.Is(err, domain.ErrAccountFrozen):
		return http.StatusConflict, "ACCOUNT_FROZEN", err.Error()
	case errors.Is(err, domain.ErrAccountClosed):
		return http.StatusConflict, "ACCOUNT_CLOSED", err.Error()
	case errors.Is(err, domain.ErrIdempotencyConflict):
		return http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error()
	case errors.Is(err, domain.ErrIdempotencyInProgress):
		return http.StatusConflict, "IDEMPOTENCY_IN_PROGRESS", err.Error()
	default:
		return http.StatusInternalServerError, "INTERNAL_ERROR", "an unexpected internal error occurred"
	}
}
