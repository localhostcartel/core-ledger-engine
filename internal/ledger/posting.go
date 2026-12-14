package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/localhostcartel/core-ledger-engine/internal/domain"
)

// PostResult wraps a posted JournalTransaction and whether it was replayed via idempotency.
type PostResult struct {
	Transaction domain.JournalTransaction `json:"transaction"`
	Replayed    bool                      `json:"replayed"`
}

// PostTransaction atomically posts a balanced multi-leg double-entry transaction with:
//   - deterministic idempotency deduplication (rejecting payload mismatches)
//   - deadlock-free sorted row-level locking (SELECT ... FOR UPDATE)
//   - negative-balance overdraft prevention
//   - serialized SHA-256 audit hash chaining.
func (s *Service) PostTransaction(ctx context.Context, req domain.PostTransactionRequest) (PostResult, error) {
	if err := req.Validate(); err != nil {
		return PostResult{}, err
	}

	reqHash, err := domain.HashRequestPayload(req)
	if err != nil {
		return PostResult{}, err
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel: pgx.ReadCommitted,
	})
	if err != nil {
		return PostResult{}, fmt.Errorf("begin posting tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	replayedTx, claimed, err := s.claimOrReplayIdempotency(ctx, tx, req.IdempotencyKey, reqHash)
	if err != nil {
		return PostResult{}, err
	}
	if !claimed {
		if err := tx.Commit(ctx); err != nil {
			return PostResult{}, fmt.Errorf("commit idempotency replay: %w", err)
		}
		return PostResult{Transaction: replayedTx, Replayed: true}, nil
	}

	// Lock all involved accounts in deterministic sorted UUID order to prevent deadlocks.
	uniqueAccountIDs := sortedUniqueAccountIDs(req.Legs)
	lockedAccounts, err := lockAccountsForUpdate(ctx, tx, uniqueAccountIDs)
	if err != nil {
		return PostResult{}, err
	}

	// Validate each leg against account rules and compute sequential post-entry balance snapshots.
	balanceAfterPerLeg := make([]int64, len(req.Legs))
	modifiedAccounts := make(map[string]struct{}, len(uniqueAccountIDs))
	for i, leg := range req.Legs {
		acct, ok := lockedAccounts[leg.AccountID]
		if !ok {
			return PostResult{}, fmt.Errorf("%w: %s", domain.ErrAccountNotFound, leg.AccountID)
		}
		nextBalance, err := acct.ValidateForPosting(leg.Currency, leg.Direction, leg.AmountMinor)
		if err != nil {
			return PostResult{}, err
		}
		acct.BalanceMinor = nextBalance
		acct.Version++
		lockedAccounts[leg.AccountID] = acct
		balanceAfterPerLeg[i] = nextBalance
		modifiedAccounts[leg.AccountID] = struct{}{}
	}

	postedAt := time.Now().UTC().Truncate(time.Microsecond)

	// Persist updated account balances in deterministic order.
	for _, acctID := range uniqueAccountIDs {
		if _, touched := modifiedAccounts[acctID]; !touched {
			continue
		}
		acct := lockedAccounts[acctID]
		const updateAcctSQL = `
			UPDATE accounts
			SET balance_minor = $1, version = version + 1, updated_at = $2
			WHERE id = $3
		`
		if _, err := tx.Exec(ctx, updateAcctSQL, acct.BalanceMinor, postedAt, acct.ID); err != nil {
			return PostResult{}, fmt.Errorf("update account %s balance: %w", acct.ID, err)
		}
	}

	txID, err := domain.NewUUID()
	if err != nil {
		return PostResult{}, err
	}
	meta := req.Metadata
	if meta == nil {
		meta = map[string]string{}
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return PostResult{}, fmt.Errorf("marshal tx metadata: %w", err)
	}

	const insertTxSQL = `
		INSERT INTO journal_transactions (id, idempotency_key, reference, description, status, metadata, posted_at)
		VALUES ($1, $2, $3, $4, 'POSTED', $5, $6)
	`
	if _, err := tx.Exec(ctx, insertTxSQL, txID, req.IdempotencyKey, req.Reference, req.Description, metaJSON, postedAt); err != nil {
		return PostResult{}, fmt.Errorf("insert journal_transaction: %w", err)
	}

	// Lock the global audit chain head last to minimize lock contention across concurrent transfers.
	var lastSeq int64
	var prevHash string
	const lockHeadSQL = `SELECT last_seq, last_hash FROM audit_chain_head WHERE singleton_id = 1 FOR UPDATE`
	if err := tx.QueryRow(ctx, lockHeadSQL).Scan(&lastSeq, &prevHash); err != nil {
		return PostResult{}, fmt.Errorf("lock audit_chain_head: %w", err)
	}

	entries := make([]domain.LedgerEntry, len(req.Legs))
	const insertEntrySQL = `
		INSERT INTO ledger_entries (
			id, transaction_id, account_id, currency, direction,
			amount_minor, account_balance_after, seq_num, prev_hash, entry_hash, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`

	for i, leg := range req.Legs {
		entryID, err := domain.NewUUID()
		if err != nil {
			return PostResult{}, err
		}
		lastSeq++
		entry := domain.LedgerEntry{
			ID:                  entryID,
			TransactionID:       txID,
			AccountID:           leg.AccountID,
			Currency:            leg.Currency,
			Direction:           leg.Direction,
			AmountMinor:         leg.AmountMinor,
			AccountBalanceAfter: balanceAfterPerLeg[i],
			SeqNum:              lastSeq,
			PrevHash:            prevHash,
			CreatedAt:           postedAt,
		}
		entry.EntryHash = domain.ComputeEntryHash(entry)
		prevHash = entry.EntryHash

		if _, err := tx.Exec(ctx, insertEntrySQL,
			entry.ID, entry.TransactionID, entry.AccountID, string(entry.Currency), string(entry.Direction),
			entry.AmountMinor, entry.AccountBalanceAfter, entry.SeqNum, entry.PrevHash, entry.EntryHash, entry.CreatedAt,
		); err != nil {
			return PostResult{}, fmt.Errorf("insert ledger_entry[%d]: %w", i, err)
		}
		entries[i] = entry
	}

	const updateHeadSQL = `
		UPDATE audit_chain_head
		SET last_seq = $1, last_hash = $2, updated_at = $3
		WHERE singleton_id = 1
	`
	if _, err := tx.Exec(ctx, updateHeadSQL, lastSeq, prevHash, postedAt); err != nil {
		return PostResult{}, fmt.Errorf("update audit_chain_head: %w", err)
	}

	jtx := domain.JournalTransaction{
		ID:             txID,
		IdempotencyKey: req.IdempotencyKey,
		Reference:      req.Reference,
		Description:    req.Description,
		Status:         "POSTED",
		Metadata:       meta,
		PostedAt:       postedAt,
		Entries:        entries,
	}

	respJSON, err := json.Marshal(jtx)
	if err != nil {
		return PostResult{}, fmt.Errorf("marshal idempotency response: %w", err)
	}

	const completeIdempSQL = `
		UPDATE idempotency_keys
		SET status = 'COMPLETED',
		    transaction_id = $1,
		    response_status = 201,
		    response_body = $2,
		    updated_at = $3
		WHERE key = $4
	`
	if _, err := tx.Exec(ctx, completeIdempSQL, txID, respJSON, postedAt, req.IdempotencyKey); err != nil {
		return PostResult{}, fmt.Errorf("finalize idempotency key: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return PostResult{}, fmt.Errorf("commit posting tx: %w", err)
	}

	return PostResult{Transaction: jtx, Replayed: false}, nil
}

// GetTransaction fetches a posted journal transaction and its ordered ledger entries by ID.
func (s *Service) GetTransaction(ctx context.Context, txID string) (domain.JournalTransaction, error) {
	if err := domain.ValidateUUID(txID); err != nil {
		return domain.JournalTransaction{}, err
	}
	return loadTransactionWithEntries(ctx, s.pool, txID)
}

func (s *Service) claimOrReplayIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	key string,
	reqHash string,
) (domain.JournalTransaction, bool, error) {
	expiresAt := time.Now().UTC().Add(s.idempotencyTTL).Truncate(time.Microsecond)

	// Up to 2 attempts handle the narrow race where a concurrent holder rolled back after our INSERT skipped.
	for attempt := 0; attempt < 2; attempt++ {
		const claimSQL = `
			INSERT INTO idempotency_keys (key, request_hash, status, expires_at)
			VALUES ($1, $2, 'IN_PROGRESS', $3)
			ON CONFLICT (key) DO NOTHING
		`
		tag, err := tx.Exec(ctx, claimSQL, key, reqHash, expiresAt)
		if err != nil {
			return domain.JournalTransaction{}, false, fmt.Errorf("claim idempotency key: %w", err)
		}
		if tag.RowsAffected() == 1 {
			return domain.JournalTransaction{}, true, nil
		}

		// Lock existing key row; blocks until concurrent holder commits or rolls back.
		const selectSQL = `
			SELECT request_hash, status, transaction_id, response_body
			FROM idempotency_keys
			WHERE key = $1
			FOR UPDATE
		`
		var storedHash string
		var status domain.IdempotencyStatus
		var txID *string
		var responseBody []byte

		err = tx.QueryRow(ctx, selectSQL, key).Scan(&storedHash, &status, &txID, &responseBody)
		if errors.Is(err, pgx.ErrNoRows) {
			// Concurrent holder rolled back cleanly; retry claiming.
			continue
		}
		if err != nil {
			return domain.JournalTransaction{}, false, fmt.Errorf("read idempotency key: %w", err)
		}

		if storedHash != reqHash {
			return domain.JournalTransaction{}, false, domain.ErrIdempotencyConflict
		}

		switch status {
		case domain.IdempotencyStatusCompleted:
			if len(responseBody) > 0 {
				var replayed domain.JournalTransaction
				if err := json.Unmarshal(responseBody, &replayed); err == nil {
					return replayed, false, nil
				}
			}
			if txID != nil {
				replayed, err := loadTransactionWithEntries(ctx, tx, *txID)
				if err != nil {
					return domain.JournalTransaction{}, false, err
				}
				return replayed, false, nil
			}
			return domain.JournalTransaction{}, false, errors.New("completed idempotency record missing response")
		case domain.IdempotencyStatusInProgress:
			return domain.JournalTransaction{}, false, domain.ErrIdempotencyInProgress
		case domain.IdempotencyStatusFailed:
			return domain.JournalTransaction{}, false, domain.ErrIdempotencyConflict
		default:
			return domain.JournalTransaction{}, false, fmt.Errorf("unknown idempotency status %q", status)
		}
	}

	return domain.JournalTransaction{}, false, domain.ErrIdempotencyInProgress
}

func sortedUniqueAccountIDs(legs []domain.PostingLeg) []string {
	seen := make(map[string]struct{}, len(legs))
	ids := make([]string, 0, len(legs))
	for _, leg := range legs {
		if _, ok := seen[leg.AccountID]; !ok {
			seen[leg.AccountID] = struct{}{}
			ids = append(ids, leg.AccountID)
		}
	}
	sort.Strings(ids)
	return ids
}

func lockAccountsForUpdate(ctx context.Context, tx pgx.Tx, sortedIDs []string) (map[string]domain.Account, error) {
	const lockSQL = `
		SELECT id, name, account_type, currency, allow_negative,
		       balance_minor, version, status, metadata, created_at, updated_at
		FROM accounts
		WHERE id = ANY($1::uuid[])
		ORDER BY id ASC
		FOR UPDATE
	`
	rows, err := tx.Query(ctx, lockSQL, sortedIDs)
	if err != nil {
		return nil, fmt.Errorf("lock accounts: %w", err)
	}
	defer rows.Close()

	accounts := make(map[string]domain.Account, len(sortedIDs))
	for rows.Next() {
		var acct domain.Account
		var rawMeta []byte
		if err := rows.Scan(
			&acct.ID, &acct.Name, &acct.Type, &acct.Currency, &acct.AllowNegative,
			&acct.BalanceMinor, &acct.Version, &acct.Status, &rawMeta, &acct.CreatedAt, &acct.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan locked account: %w", err)
		}
		if len(rawMeta) > 0 {
			_ = json.Unmarshal(rawMeta, &acct.Metadata)
		}
		acct.CreatedAt = acct.CreatedAt.UTC()
		acct.UpdatedAt = acct.UpdatedAt.UTC()
		accounts[acct.ID] = acct
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate locked accounts: %w", err)
	}

	for _, id := range sortedIDs {
		if _, ok := accounts[id]; !ok {
			return nil, fmt.Errorf("%w: %s", domain.ErrAccountNotFound, id)
		}
	}

	return accounts, nil
}

func loadTransactionWithEntries(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, txID string) (domain.JournalTransaction, error) {
	const txSQL = `
		SELECT id, idempotency_key, reference, description, status, metadata, posted_at
		FROM journal_transactions
		WHERE id = $1
	`
	var jtx domain.JournalTransaction
	var rawMeta []byte
	if err := q.QueryRow(ctx, txSQL, txID).Scan(
		&jtx.ID, &jtx.IdempotencyKey, &jtx.Reference, &jtx.Description, &jtx.Status, &rawMeta, &jtx.PostedAt,
	); err != nil {
		return domain.JournalTransaction{}, fmt.Errorf("load transaction %s: %w", txID, err)
	}
	if len(rawMeta) > 0 {
		_ = json.Unmarshal(rawMeta, &jtx.Metadata)
	}
	jtx.PostedAt = jtx.PostedAt.UTC()

	const entriesSQL = `
		SELECT id, transaction_id, account_id, currency, direction,
		       amount_minor, account_balance_after, seq_num, prev_hash, entry_hash, created_at
		FROM ledger_entries
		WHERE transaction_id = $1
		ORDER BY seq_num ASC
	`
	rows, err := q.Query(ctx, entriesSQL, txID)
	if err != nil {
		return domain.JournalTransaction{}, fmt.Errorf("load entries for tx %s: %w", txID, err)
	}
	defer rows.Close()

	for rows.Next() {
		var e domain.LedgerEntry
		if err := rows.Scan(
			&e.ID, &e.TransactionID, &e.AccountID, &e.Currency, &e.Direction,
			&e.AmountMinor, &e.AccountBalanceAfter, &e.SeqNum, &e.PrevHash, &e.EntryHash, &e.CreatedAt,
		); err != nil {
			return domain.JournalTransaction{}, fmt.Errorf("scan entry for tx %s: %w", txID, err)
		}
		e.CreatedAt = e.CreatedAt.UTC()
		jtx.Entries = append(jtx.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return domain.JournalTransaction{}, fmt.Errorf("iterate entries for tx %s: %w", txID, err)
	}
	return jtx, nil
}
