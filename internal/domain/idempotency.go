package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// IdempotencyStatus tracks the execution lifecycle of an idempotent request key.
type IdempotencyStatus string

const (
	IdempotencyStatusInProgress IdempotencyStatus = "IN_PROGRESS"
	IdempotencyStatusCompleted  IdempotencyStatus = "COMPLETED"
	IdempotencyStatusFailed     IdempotencyStatus = "FAILED"
)

// IdempotencyRecord persists request deduplication state atomically alongside ledger transactions.
type IdempotencyRecord struct {
	Key            string            `json:"key"`
	RequestHash    string            `json:"request_hash"`
	Status         IdempotencyStatus `json:"status"`
	TransactionID  *string           `json:"transaction_id,omitempty"`
	ResponseStatus *int              `json:"response_status,omitempty"`
	ResponseBody   json.RawMessage   `json:"response_body,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	ExpiresAt      time.Time         `json:"expires_at"`
}

// HashRequestPayload produces a deterministic SHA-256 hex digest of a JSON-serializable payload.
// Go's encoding/json deterministically sorts map keys when marshaling.
func HashRequestPayload(payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal idempotency payload: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
