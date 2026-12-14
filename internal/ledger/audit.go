package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/localhostcartel/core-ledger-engine/internal/domain"
)

// VerifyAuditChain validates the entire append-only SHA-256 ledger hash chain,
// sequence contiguity, chain-head consistency, and per-currency global trial balance.
func (s *Service) VerifyAuditChain(ctx context.Context) (domain.AuditVerificationReport, error) {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return domain.AuditVerificationReport{}, fmt.Errorf("begin audit read tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var headSeq int64
	var headHash string
	if err := tx.QueryRow(ctx, `SELECT last_seq, last_hash FROM audit_chain_head WHERE singleton_id = 1`).
		Scan(&headSeq, &headHash); err != nil {
		return domain.AuditVerificationReport{}, fmt.Errorf("read audit_chain_head: %w", err)
	}

	const entriesSQL = `
		SELECT id, transaction_id, account_id, currency, direction,
		       amount_minor, account_balance_after, seq_num, prev_hash, entry_hash, created_at
		FROM ledger_entries
		ORDER BY seq_num ASC
	`
	rows, err := tx.Query(ctx, entriesSQL)
	if err != nil {
		return domain.AuditVerificationReport{}, fmt.Errorf("query audit chain: %w", err)
	}
	defer rows.Close()

	expectedSeq := int64(1)
	expectedPrev := domain.GenesisHash
	var firstSeq, lastSeq, checked int64

	for rows.Next() {
		var e domain.LedgerEntry
		if err := rows.Scan(
			&e.ID, &e.TransactionID, &e.AccountID, &e.Currency, &e.Direction,
			&e.AmountMinor, &e.AccountBalanceAfter, &e.SeqNum, &e.PrevHash, &e.EntryHash, &e.CreatedAt,
		); err != nil {
			return domain.AuditVerificationReport{}, fmt.Errorf("scan audit entry: %w", err)
		}
		e.CreatedAt = e.CreatedAt.UTC()

		if checked == 0 {
			firstSeq = e.SeqNum
		}
		checked++

		if e.SeqNum != expectedSeq {
			broken := e.SeqNum
			return domain.AuditVerificationReport{
				Valid:          false,
				EntriesChecked: checked,
				FirstSeq:       firstSeq,
				LastSeq:        lastSeq,
				HeadHash:       expectedPrev,
				BrokenAtSeq:    &broken,
				FailureReason:  fmt.Sprintf("sequence gap: got seq %d, expected %d", e.SeqNum, expectedSeq),
				VerifiedAtUTC:  nowStr,
			}, nil
		}

		if err := domain.VerifyEntryHash(e, expectedPrev); err != nil {
			broken := e.SeqNum
			return domain.AuditVerificationReport{
				Valid:          false,
				EntriesChecked: checked,
				FirstSeq:       firstSeq,
				LastSeq:        lastSeq,
				HeadHash:       expectedPrev,
				BrokenAtSeq:    &broken,
				FailureReason:  err.Error(),
				VerifiedAtUTC:  nowStr,
			}, nil
		}

		expectedPrev = e.EntryHash
		lastSeq = e.SeqNum
		expectedSeq++
	}
	if err := rows.Err(); err != nil {
		return domain.AuditVerificationReport{}, fmt.Errorf("iterate audit chain: %w", err)
	}

	if lastSeq != headSeq || expectedPrev != headHash {
		broken := lastSeq
		return domain.AuditVerificationReport{
			Valid:          false,
			EntriesChecked: checked,
			FirstSeq:       firstSeq,
			LastSeq:        lastSeq,
			HeadHash:       expectedPrev,
			BrokenAtSeq:    &broken,
			FailureReason: fmt.Sprintf(
				"chain head mismatch: entries end at (seq=%d, hash=%s), head is (seq=%d, hash=%s)",
				lastSeq, expectedPrev, headSeq, headHash,
			),
			VerifiedAtUTC: nowStr,
		}, nil
	}

	// Verify global per-currency trial balance: SUM(DEBIT) - SUM(CREDIT) == 0 across every currency.
	const trialSQL = `
		SELECT currency,
		       COALESCE(SUM(CASE WHEN direction = 'DEBIT' THEN amount_minor ELSE -amount_minor END), 0)::BIGINT AS net
		FROM ledger_entries
		GROUP BY currency
		HAVING COALESCE(SUM(CASE WHEN direction = 'DEBIT' THEN amount_minor ELSE -amount_minor END), 0) <> 0
	`
	var imbalancedCur string
	var netDrift int64
	err = tx.QueryRow(ctx, trialSQL).Scan(&imbalancedCur, &netDrift)
	if err == nil {
		return domain.AuditVerificationReport{
			Valid:          false,
			EntriesChecked: checked,
			FirstSeq:       firstSeq,
			LastSeq:        lastSeq,
			HeadHash:       expectedPrev,
			FailureReason:  fmt.Sprintf("global trial balance drift for currency %s: net=%d", imbalancedCur, netDrift),
			VerifiedAtUTC:  nowStr,
		}, nil
	}
	if err != pgx.ErrNoRows {
		return domain.AuditVerificationReport{}, fmt.Errorf("verify global trial balance: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return domain.AuditVerificationReport{}, fmt.Errorf("commit audit read tx: %w", err)
	}

	return domain.AuditVerificationReport{
		Valid:          true,
		EntriesChecked: checked,
		FirstSeq:       firstSeq,
		LastSeq:        lastSeq,
		HeadHash:       expectedPrev,
		VerifiedAtUTC:  nowStr,
	}, nil
}
