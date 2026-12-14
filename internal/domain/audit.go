package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
)

// GenesisHash is the 64-hex-character zero anchor seeded in audit_chain_head.
const GenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

// ComputeEntryHash computes the deterministic SHA-256 hash linking a LedgerEntry
// to the previous entry in the global append-only audit chain.
func ComputeEntryHash(e LedgerEntry) string {
	canonical := fmt.Sprintf(
		"%d|%s|%s|%s|%s|%s|%s|%d|%d|%s",
		e.SeqNum,
		e.PrevHash,
		e.ID,
		e.TransactionID,
		e.AccountID,
		e.Currency,
		e.Direction,
		e.AmountMinor,
		e.AccountBalanceAfter,
		e.CreatedAt.UTC().Format(time.RFC3339Nano),
	)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// VerifyEntryHash checks whether an entry's stored EntryHash matches its recomputed SHA-256 digest
// and its PrevHash matches expectedPrevHash.
func VerifyEntryHash(e LedgerEntry, expectedPrevHash string) error {
	if e.PrevHash != expectedPrevHash {
		return fmt.Errorf("%w: seq %d prev_hash mismatch (got %s, want %s)", ErrAuditChainBroken, e.SeqNum, e.PrevHash, expectedPrevHash)
	}
	expected := ComputeEntryHash(e)
	if e.EntryHash != expected {
		return fmt.Errorf("%w: seq %d entry_hash mismatch (got %s, want %s)", ErrAuditChainBroken, e.SeqNum, e.EntryHash, expected)
	}
	return nil
}

// AuditVerificationReport summarizes the cryptographic verification result over the ledger chain.
type AuditVerificationReport struct {
	Valid            bool   `json:"valid"`
	EntriesChecked   int64  `json:"entries_checked"`
	FirstSeq         int64  `json:"first_seq"`
	LastSeq          int64  `json:"last_seq"`
	HeadHash         string `json:"head_hash"`
	BrokenAtSeq      *int64 `json:"broken_at_seq,omitempty"`
	FailureReason    string `json:"failure_reason,omitempty"`
	VerifiedAtUTC    string `json:"verified_at_utc"`
}
