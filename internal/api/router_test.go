package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/localhostcartel/core-ledger-engine/internal/api"
	"github.com/localhostcartel/core-ledger-engine/internal/domain"
	"github.com/localhostcartel/core-ledger-engine/internal/ledger"
	"github.com/localhostcartel/core-ledger-engine/internal/storage/postgres"
)

func setupAPIServer(t *testing.T) *httptest.Server {
	t.Helper()

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = readEnvFile("../../.env", "DATABASE_URL")
	}
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping API integration tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	// Serialize DB-mutating integration test packages against each other when go test runs packages in parallel.
	lockConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire test lock conn: %v", err)
	}
	if _, err := lockConn.Exec(ctx, `SELECT pg_advisory_lock(842910)`); err != nil {
		lockConn.Release()
		t.Fatalf("acquire pg_advisory_lock: %v", err)
	}
	t.Cleanup(func() {
		unlockCtx, uCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer uCancel()
		_, _ = lockConn.Exec(unlockCtx, `SELECT pg_advisory_unlock(842910)`)
		lockConn.Release()
	})

	_, err = pool.Exec(ctx, `
		TRUNCATE TABLE idempotency_keys, ledger_entries, journal_transactions, accounts CASCADE;
		UPDATE audit_chain_head
		SET last_seq = 0,
		    last_hash = '0000000000000000000000000000000000000000000000000000000000000000',
		    updated_at = NOW()
		WHERE singleton_id = 1;
	`)
	if err != nil {
		t.Fatalf("reset db: %v", err)
	}

	svc := ledger.NewService(pool, 24*time.Hour)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	srv := httptest.NewServer(api.NewRouter(svc, pool, logger))
	t.Cleanup(srv.Close)
	return srv
}

func readEnvFile(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func doJSON(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var buf io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		buf = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http do %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read resp body: %v", err)
	}
	return resp, respBytes
}

func TestEndToEndLedgerRESTAPI(t *testing.T) {
	srv := setupAPIServer(t)

	// 1. Health check & security headers.
	resp, _ := doJSON(t, http.MethodGet, srv.URL+"/healthz", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("X-Frame-Options") != "DENY" ||
		resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing expected security headers: %v", resp.Header)
	}

	// 2. Create accounts (Treasury ASSET + Alice & Bob LIABILITY in USD).
	createAcct := func(name, typ, cur string) domain.Account {
		r, b := doJSON(t, http.MethodPost, srv.URL+"/v1/accounts", map[string]any{
			"name": name, "account_type": typ, "currency": cur,
		}, nil)
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("create account failed (%d): %s", r.StatusCode, b)
		}
		var acct domain.Account
		if err := json.Unmarshal(b, &acct); err != nil {
			t.Fatalf("unmarshal account: %v", err)
		}
		return acct
	}
	treasury := createAcct("Treasury", "ASSET", "USD")
	alice := createAcct("Alice", "LIABILITY", "USD")
	bob := createAcct("Bob", "LIABILITY", "USD")

	// 3. Post funding transaction using Idempotency-Key header.
	fundPayload := map[string]any{
		"reference":   "API-FUND-1",
		"description": "Fund Alice",
		"legs": []map[string]any{
			{"account_id": treasury.ID, "currency": "USD", "direction": "DEBIT", "amount_minor": 50000},
			{"account_id": alice.ID, "currency": "USD", "direction": "CREDIT", "amount_minor": 50000},
		},
	}
	r1, b1 := doJSON(t, http.MethodPost, srv.URL+"/v1/transactions", fundPayload, map[string]string{
		"Idempotency-Key": "api-fund-key-1",
	})
	if r1.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 on post tx, got %d: %s", r1.StatusCode, b1)
	}
	var postRes ledger.PostResult
	if err := json.Unmarshal(b1, &postRes); err != nil {
		t.Fatalf("unmarshal post result: %v", err)
	}

	// 4. Replay exact same request -> 200 OK with X-Idempotent-Replay: true.
	r2, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/transactions", fundPayload, map[string]string{
		"Idempotency-Key": "api-fund-key-1",
	})
	if r2.StatusCode != http.StatusOK || r2.Header.Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("expected 200 replay with header, got status=%d header=%q", r2.StatusCode, r2.Header.Get("X-Idempotent-Replay"))
	}

	// 5. Idempotency conflict with changed payload -> 409 Conflict.
	conflictPayload := map[string]any{
		"legs": []map[string]any{
			{"account_id": treasury.ID, "currency": "USD", "direction": "DEBIT", "amount_minor": 100},
			{"account_id": alice.ID, "currency": "USD", "direction": "CREDIT", "amount_minor": 100},
		},
	}
	rConf, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/transactions", conflictPayload, map[string]string{
		"Idempotency-Key": "api-fund-key-1",
	})
	if rConf.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on idempotency conflict, got %d", rConf.StatusCode)
	}

	// 6. Transfer Alice -> Bob (12500 cents) and check unbalanced / overdraft errors -> 422.
	rXfer, bXfer := doJSON(t, http.MethodPost, srv.URL+"/v1/transactions", map[string]any{
		"idempotency_key": "api-xfer-1",
		"legs": []map[string]any{
			{"account_id": alice.ID, "currency": "USD", "direction": "DEBIT", "amount_minor": 12500},
			{"account_id": bob.ID, "currency": "USD", "direction": "CREDIT", "amount_minor": 12500},
		},
	}, nil)
	if rXfer.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 on transfer, got %d: %s", rXfer.StatusCode, bXfer)
	}

	rUnbal, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/transactions", map[string]any{
		"idempotency_key": "api-bad-unbal",
		"legs": []map[string]any{
			{"account_id": alice.ID, "currency": "USD", "direction": "DEBIT", "amount_minor": 100},
			{"account_id": bob.ID, "currency": "USD", "direction": "CREDIT", "amount_minor": 99},
		},
	}, nil)
	if rUnbal.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on unbalanced tx, got %d", rUnbal.StatusCode)
	}

	// 7. Query balance, statement, transaction, and audit verify.
	rBal, bBal := doJSON(t, http.MethodGet, srv.URL+"/v1/accounts/"+alice.ID, nil, nil)
	if rBal.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on get balance, got %d", rBal.StatusCode)
	}
	var balView ledger.AccountBalanceView
	if err := json.Unmarshal(bBal, &balView); err != nil {
		t.Fatalf("unmarshal balance view: %v", err)
	}
	if balView.Account.BalanceMinor != 37500 || balView.DerivedBalanceMinor != 37500 || balView.BalanceDriftMinor != 0 {
		t.Fatalf("unexpected alice balance view: %+v", balView)
	}

	rStmt, bStmt := doJSON(t, http.MethodGet, srv.URL+"/v1/accounts/"+alice.ID+"/statement?limit=10&offset=0", nil, nil)
	if rStmt.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on statement, got %d", rStmt.StatusCode)
	}
	var stmt ledger.AccountStatement
	if err := json.Unmarshal(bStmt, &stmt); err != nil || len(stmt.Entries) != 2 {
		t.Fatalf("expected 2 statement entries, got len=%d err=%v", len(stmt.Entries), err)
	}

	rTx, _ := doJSON(t, http.MethodGet, srv.URL+"/v1/transactions/"+postRes.Transaction.ID, nil, nil)
	if rTx.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on get transaction, got %d", rTx.StatusCode)
	}

	rAudit, bAudit := doJSON(t, http.MethodGet, srv.URL+"/v1/audit/verify", nil, nil)
	if rAudit.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on audit verify, got %d: %s", rAudit.StatusCode, bAudit)
	}
	var report domain.AuditVerificationReport
	if err := json.Unmarshal(bAudit, &report); err != nil {
		t.Fatalf("unmarshal audit report: %v", err)
	}
	if !report.Valid || report.EntriesChecked != 4 {
		t.Fatalf("unexpected audit report: %+v", report)
	}
}
