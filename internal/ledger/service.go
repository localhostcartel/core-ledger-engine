package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/localhostcartel/core-ledger-engine/internal/domain"
)

// Service orchestrates ACID double-entry accounting operations against PostgreSQL.
type Service struct {
	pool           *pgxpool.Pool
	idempotencyTTL time.Duration
}

// NewService constructs a ledger Service with the given connection pool and idempotency TTL.
func NewService(pool *pgxpool.Pool, idempotencyTTL time.Duration) *Service {
	if idempotencyTTL <= 0 {
		idempotencyTTL = 24 * time.Hour
	}
	return &Service{
		pool:           pool,
		idempotencyTTL: idempotencyTTL,
	}
}

// CreateAccountInput defines parameters for opening a new ledger account.
type CreateAccountInput struct {
	Name          string            `json:"name"`
	Type          string            `json:"account_type"`
	Currency      string            `json:"currency"`
	AllowNegative bool              `json:"allow_negative"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// AccountBalanceView combines the persisted account state with the balance derived independently
// from immutable ledger_entries to prove zero balance drift.
type AccountBalanceView struct {
	Account             domain.Account `json:"account"`
	DerivedBalanceMinor int64          `json:"derived_balance_minor"`
	BalanceDriftMinor   int64          `json:"balance_drift_minor"`
	DebitTotalMinor     int64          `json:"debit_total_minor"`
	CreditTotalMinor    int64          `json:"credit_total_minor"`
}

// AccountStatement holds an account's derived balance alongside its paginated ledger entries.
type AccountStatement struct {
	Balance AccountBalanceView   `json:"balance"`
	Entries []domain.LedgerEntry `json:"entries"`
	Limit   int                  `json:"limit"`
	Offset  int                  `json:"offset"`
}

// CreateAccount validates and inserts a new single-currency ledger account.
func (s *Service) CreateAccount(ctx context.Context, in CreateAccountInput) (domain.Account, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return domain.Account{}, domain.ErrInvalidAccountName
	}
	acctType, err := domain.ParseAccountType(in.Type)
	if err != nil {
		return domain.Account{}, err
	}
	currency, err := domain.ParseCurrency(in.Currency)
	if err != nil {
		return domain.Account{}, err
	}
	id, err := domain.NewUUID()
	if err != nil {
		return domain.Account{}, err
	}

	meta := in.Metadata
	if meta == nil {
		meta = map[string]string{}
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return domain.Account{}, fmt.Errorf("marshal account metadata: %w", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)

	const query = `
		INSERT INTO accounts (
			id, name, account_type, currency, allow_negative,
			balance_minor, version, status, metadata, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, 0, 1, 'ACTIVE', $6, $7, $7)
		RETURNING id, name, account_type, currency, allow_negative,
		          balance_minor, version, status, metadata, created_at, updated_at
	`

	var acct domain.Account
	var rawMeta []byte
	err = s.pool.QueryRow(ctx, query,
		id, name, string(acctType), string(currency), in.AllowNegative, metaJSON, now,
	).Scan(
		&acct.ID, &acct.Name, &acct.Type, &acct.Currency, &acct.AllowNegative,
		&acct.BalanceMinor, &acct.Version, &acct.Status, &rawMeta, &acct.CreatedAt, &acct.UpdatedAt,
	)
	if err != nil {
		return domain.Account{}, fmt.Errorf("insert account: %w", err)
	}
	if len(rawMeta) > 0 {
		_ = json.Unmarshal(rawMeta, &acct.Metadata)
	}
	acct.CreatedAt = acct.CreatedAt.UTC()
	acct.UpdatedAt = acct.UpdatedAt.UTC()
	return acct, nil
}

// GetAccountBalance fetches an account and independently derives its balance from ledger_entries.
func (s *Service) GetAccountBalance(ctx context.Context, accountID string) (AccountBalanceView, error) {
	if err := domain.ValidateUUID(accountID); err != nil {
		return AccountBalanceView{}, err
	}

	// Snapshot both account row and entry sums inside a REPEATABLE READ transaction
	// so concurrent postings cannot skew the drift comparison.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return AccountBalanceView{}, fmt.Errorf("begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	acct, err := loadAccount(ctx, tx, accountID)
	if err != nil {
		return AccountBalanceView{}, err
	}

	const sumQuery = `
		SELECT
			COALESCE(SUM(CASE WHEN direction = 'DEBIT' THEN amount_minor ELSE 0 END), 0)::BIGINT AS debits,
			COALESCE(SUM(CASE WHEN direction = 'CREDIT' THEN amount_minor ELSE 0 END), 0)::BIGINT AS credits
		FROM ledger_entries
		WHERE account_id = $1
	`
	var debits, credits int64
	if err := tx.QueryRow(ctx, sumQuery, accountID).Scan(&debits, &credits); err != nil {
		return AccountBalanceView{}, fmt.Errorf("derive account balance: %w", err)
	}

	derived := credits - debits
	if acct.Type.NormalBalance() == domain.DirectionDebit {
		derived = debits - credits
	}

	if err := tx.Commit(ctx); err != nil {
		return AccountBalanceView{}, fmt.Errorf("commit read tx: %w", err)
	}

	return AccountBalanceView{
		Account:             acct,
		DerivedBalanceMinor: derived,
		BalanceDriftMinor:   acct.BalanceMinor - derived,
		DebitTotalMinor:     debits,
		CreditTotalMinor:    credits,
	}, nil
}

// GetAccountStatement returns an account's derived balance and reverse-chronological ledger entries.
func (s *Service) GetAccountStatement(ctx context.Context, accountID string, limit, offset int) (AccountStatement, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}

	view, err := s.GetAccountBalance(ctx, accountID)
	if err != nil {
		return AccountStatement{}, err
	}

	const entriesQuery = `
		SELECT id, transaction_id, account_id, currency, direction,
		       amount_minor, account_balance_after, seq_num, prev_hash, entry_hash, created_at
		FROM ledger_entries
		WHERE account_id = $1
		ORDER BY seq_num DESC
		LIMIT $2 OFFSET $3
	`
	rows, err := s.pool.Query(ctx, entriesQuery, accountID, limit, offset)
	if err != nil {
		return AccountStatement{}, fmt.Errorf("query account entries: %w", err)
	}
	defer rows.Close()

	entries := make([]domain.LedgerEntry, 0)
	for rows.Next() {
		var e domain.LedgerEntry
		if err := rows.Scan(
			&e.ID, &e.TransactionID, &e.AccountID, &e.Currency, &e.Direction,
			&e.AmountMinor, &e.AccountBalanceAfter, &e.SeqNum, &e.PrevHash, &e.EntryHash, &e.CreatedAt,
		); err != nil {
			return AccountStatement{}, fmt.Errorf("scan ledger entry: %w", err)
		}
		e.CreatedAt = e.CreatedAt.UTC()
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return AccountStatement{}, fmt.Errorf("iterate ledger entries: %w", err)
	}

	return AccountStatement{
		Balance: view,
		Entries: entries,
		Limit:   limit,
		Offset:  offset,
	}, nil
}

func loadAccount(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, accountID string) (domain.Account, error) {
	const query = `
		SELECT id, name, account_type, currency, allow_negative,
		       balance_minor, version, status, metadata, created_at, updated_at
		FROM accounts
		WHERE id = $1
	`
	var acct domain.Account
	var rawMeta []byte
	err := q.QueryRow(ctx, query, accountID).Scan(
		&acct.ID, &acct.Name, &acct.Type, &acct.Currency, &acct.AllowNegative,
		&acct.BalanceMinor, &acct.Version, &acct.Status, &rawMeta, &acct.CreatedAt, &acct.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Account{}, fmt.Errorf("%w: %s", domain.ErrAccountNotFound, accountID)
		}
		return domain.Account{}, fmt.Errorf("load account %s: %w", accountID, err)
	}
	if len(rawMeta) > 0 {
		_ = json.Unmarshal(rawMeta, &acct.Metadata)
	}
	acct.CreatedAt = acct.CreatedAt.UTC()
	acct.UpdatedAt = acct.UpdatedAt.UTC()
	return acct, nil
}
