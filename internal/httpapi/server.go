// Package httpapi exposes the wallet funding and payout endpoints over HTTP.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/finecore/embedded-wallet/internal/ledger"
)

// Service is the money-movement behaviour the HTTP layer depends on.
// ledger.Store satisfies it; tests can substitute a fake.
type Service interface {
	Fund(ctx context.Context, walletID string, req ledger.FundRequest) (ledger.FundResult, bool, error)
	Payout(ctx context.Context, walletID string, req ledger.PayoutRequest) (ledger.PayoutResult, bool, error)
	Ping(ctx context.Context) error
}

// Server wires the routes to the service.
type Server struct {
	svc    Service
	logger *slog.Logger
	router chi.Router
}

// NewServer builds the HTTP handler.
func NewServer(svc Service, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{svc: svc, logger: logger}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)

	r.Get("/healthz", s.handleHealth)
	r.Route("/v1/wallets/{wallet_id}", func(r chi.Router) {
		r.Post("/fund", s.handleFund)
		r.Post("/payout", s.handlePayout)
	})

	s.router = r
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.router.ServeHTTP(w, r) }

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// --- response helpers ----------------------------------------------------

// ErrorResponse is the structured error envelope. WalletID and Balance are
// included only when relevant to the failure.
type ErrorResponse struct {
	Error    string `json:"error"`
	Message  string `json:"message"`
	WalletID string `json:"wallet_id,omitempty"`
	Balance  *int64 `json:"balance,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, body ErrorResponse) {
	writeJSON(w, status, body)
}

// validationError reports a 400 for malformed or missing input.
func validationError(w http.ResponseWriter, msg string) {
	writeError(w, http.StatusBadRequest, ErrorResponse{Error: "validation_error", Message: msg})
}

// respondServiceError maps a domain error from the service to the right status
// and structured body. Unknown errors become a 500 without leaking internals.
func (s *Server) respondServiceError(w http.ResponseWriter, r *http.Request, err error) {
	var notFound ledger.ErrWalletNotFound
	var mismatch ledger.ErrCurrencyMismatch
	var insufficient ledger.ErrInsufficientFunds

	switch {
	case errors.As(err, &notFound):
		writeError(w, http.StatusNotFound, ErrorResponse{
			Error: "wallet_not_found", Message: notFound.Error(), WalletID: notFound.WalletID,
		})
	case errors.As(err, &mismatch):
		writeError(w, http.StatusUnprocessableEntity, ErrorResponse{
			Error: "currency_mismatch", Message: mismatch.Error(), WalletID: mismatch.WalletID,
		})
	case errors.As(err, &insufficient):
		bal := insufficient.Balance
		writeError(w, http.StatusUnprocessableEntity, ErrorResponse{
			Error: "insufficient_funds", Message: insufficient.Error(),
			WalletID: insufficient.WalletID, Balance: &bal,
		})
	default:
		s.logger.Error("unhandled service error",
			"err", err, "request_id", middleware.GetReqID(r.Context()))
		writeError(w, http.StatusInternalServerError, ErrorResponse{
			Error: "internal_error", Message: "an unexpected error occurred",
		})
	}
}
