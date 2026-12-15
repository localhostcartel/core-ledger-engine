package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/localhostcartel/core-ledger-engine/internal/domain"
	"github.com/localhostcartel/core-ledger-engine/internal/ledger"
)

const maxBodyBytes = 1 << 20 // 1 MiB

// Server exposes HTTP endpoints for the double-entry ledger engine.
type Server struct {
	svc    *ledger.Service
	pool   *pgxpool.Pool
	logger *slog.Logger
}

// NewRouter constructs the Chi HTTP handler with middleware and v1 ledger routes.
func NewRouter(svc *ledger.Service, pool *pgxpool.Pool, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	s := &Server{
		svc:    svc,
		pool:   pool,
		logger: logger,
	}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(securityHeaders)
	r.Use(s.requestLogger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(15 * time.Second))

	r.Get("/healthz", s.handleHealth)

	r.Route("/v1", func(r chi.Router) {
		r.Post("/accounts", s.handleCreateAccount)
		r.Get("/accounts/{accountID}", s.handleGetAccountBalance)
		r.Get("/accounts/{accountID}/statement", s.handleGetAccountStatement)

		r.Post("/transactions", s.handlePostTransaction)
		r.Get("/transactions/{transactionID}", s.handleGetTransaction)

		r.Get("/audit/verify", s.handleVerifyAuditChain)
	})

	return r
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		s.logger.Info("http_request",
			"request_id", middleware.GetReqID(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"status", ww.Status(),
			"bytes", ww.BytesWritten(),
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.pool.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "unhealthy",
			"error":  "database unreachable",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var req ledger.CreateAccountInput
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	acct, err := s.svc.CreateAccount(r.Context(), req)
	if err != nil {
		handleDomainError(w, r, s.logger, err)
		return
	}
	writeJSON(w, http.StatusCreated, acct)
}

func (s *Server) handleGetAccountBalance(w http.ResponseWriter, r *http.Request) {
	accountID := chi.URLParam(r, "accountID")
	view, err := s.svc.GetAccountBalance(r.Context(), accountID)
	if err != nil {
		handleDomainError(w, r, s.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGetAccountStatement(w http.ResponseWriter, r *http.Request) {
	accountID := chi.URLParam(r, "accountID")

	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeError(w, r, http.StatusBadRequest, "INVALID_QUERY_PARAM", "limit must be a positive integer")
			return
		}
		limit = v
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeError(w, r, http.StatusBadRequest, "INVALID_QUERY_PARAM", "offset must be a non-negative integer")
			return
		}
		offset = v
	}

	stmt, err := s.svc.GetAccountStatement(r.Context(), accountID, limit, offset)
	if err != nil {
		handleDomainError(w, r, s.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, stmt)
}

func (s *Server) handlePostTransaction(w http.ResponseWriter, r *http.Request) {
	var req domain.PostTransactionRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	headerKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	bodyKey := strings.TrimSpace(req.IdempotencyKey)
	if headerKey != "" && bodyKey != "" && headerKey != bodyKey {
		writeError(w, r, http.StatusBadRequest, "IDEMPOTENCY_KEY_MISMATCH", "Idempotency-Key header differs from body idempotency_key")
		return
	}
	if bodyKey == "" {
		req.IdempotencyKey = headerKey
	}

	res, err := s.svc.PostTransaction(r.Context(), req)
	if err != nil {
		handleDomainError(w, r, s.logger, err)
		return
	}

	if res.Replayed {
		w.Header().Set("X-Idempotent-Replay", "true")
		writeJSON(w, http.StatusOK, res)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleGetTransaction(w http.ResponseWriter, r *http.Request) {
	txID := chi.URLParam(r, "transactionID")
	jtx, err := s.svc.GetTransaction(r.Context(), txID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, r, http.StatusNotFound, "TRANSACTION_NOT_FOUND", "transaction not found")
			return
		}
		handleDomainError(w, r, s.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, jtx)
}

func (s *Server) handleVerifyAuditChain(w http.ResponseWriter, r *http.Request) {
	report, err := s.svc.VerifyAuditChain(r.Context())
	if err != nil {
		handleDomainError(w, r, s.logger, err)
		return
	}
	if !report.Valid {
		writeJSON(w, http.StatusConflict, report)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func decodeStrictJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("request body is empty")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("malformed JSON payload: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}
