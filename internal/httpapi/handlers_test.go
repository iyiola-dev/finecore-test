package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/finecore/embedded-wallet/internal/ledger"
)

// fakeService implements Service so the HTTP layer can be tested without a DB.
type fakeService struct {
	fundFn   func(ctx context.Context, walletID string, req ledger.FundRequest) (ledger.FundResult, bool, error)
	payoutFn func(ctx context.Context, walletID string, req ledger.PayoutRequest) (ledger.PayoutResult, bool, error)
}

func (f *fakeService) Fund(ctx context.Context, walletID string, req ledger.FundRequest) (ledger.FundResult, bool, error) {
	return f.fundFn(ctx, walletID, req)
}

func (f *fakeService) Payout(ctx context.Context, walletID string, req ledger.PayoutRequest) (ledger.PayoutResult, bool, error) {
	return f.payoutFn(ctx, walletID, req)
}

func (f *fakeService) Ping(ctx context.Context) error { return nil }

func doRequest(t *testing.T, srv http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) ErrorResponse {
	t.Helper()
	var e ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return e
}

func TestFund_HappyPath(t *testing.T) {
	svc := &fakeService{
		fundFn: func(_ context.Context, walletID string, req ledger.FundRequest) (ledger.FundResult, bool, error) {
			if walletID != "wlt_abc" {
				t.Errorf("walletID = %q", walletID)
			}
			if req.Currency != "NGN" {
				t.Errorf("currency = %q, want upper-cased NGN", req.Currency)
			}
			return ledger.FundResult{WalletID: walletID, Currency: "NGN", Amount: req.Amount, Balance: 50000, Status: "completed"}, false, nil
		},
	}
	srv := NewServer(svc, nil)

	rec := doRequest(t, srv, http.MethodPost, "/v1/wallets/wlt_abc/fund",
		`{"idempotency_key":"k1","amount":50000,"currency":"ngn","description":"order"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var res ledger.FundResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Balance != 50000 {
		t.Fatalf("balance = %d, want 50000", res.Balance)
	}
}

func TestPayout_HappyPath_Returns201(t *testing.T) {
	svc := &fakeService{
		payoutFn: func(_ context.Context, walletID string, req ledger.PayoutRequest) (ledger.PayoutResult, bool, error) {
			return ledger.PayoutResult{DisbursementID: "dsb_1", WalletID: walletID, Amount: req.Amount, Balance: 75000, Status: "pending"}, false, nil
		},
	}
	srv := NewServer(svc, nil)

	rec := doRequest(t, srv, http.MethodPost, "/v1/wallets/wlt_abc/payout",
		`{"idempotency_key":"k1","amount":25000,"currency":"NGN","destination_bank":"044","account_number":"0123456789"}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var res ledger.PayoutResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.DisbursementID != "dsb_1" {
		t.Fatalf("disbursement_id = %q", res.DisbursementID)
	}
}

func TestPayout_ReplayReturns200WithHeader(t *testing.T) {
	svc := &fakeService{
		payoutFn: func(_ context.Context, walletID string, req ledger.PayoutRequest) (ledger.PayoutResult, bool, error) {
			return ledger.PayoutResult{DisbursementID: "dsb_1", WalletID: walletID, Balance: 75000, Status: "pending"}, true, nil
		},
	}
	srv := NewServer(svc, nil)

	rec := doRequest(t, srv, http.MethodPost, "/v1/wallets/wlt_abc/payout",
		`{"idempotency_key":"k1","amount":25000,"currency":"NGN","destination_bank":"044","account_number":"0123456789"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for replay", rec.Code)
	}
	if rec.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("missing Idempotent-Replayed header")
	}
}

func TestErrorMapping(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"wallet not found", ledger.ErrWalletNotFound{WalletID: "wlt_x"}, http.StatusNotFound, "wallet_not_found"},
		{"currency mismatch", ledger.ErrCurrencyMismatch{WalletID: "wlt_x", Wallet: "NGN", Request: "USD"}, http.StatusUnprocessableEntity, "currency_mismatch"},
		{"insufficient funds", ledger.ErrInsufficientFunds{WalletID: "wlt_x", Balance: 15000, Requested: 25000}, http.StatusUnprocessableEntity, "insufficient_funds"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeService{
				payoutFn: func(context.Context, string, ledger.PayoutRequest) (ledger.PayoutResult, bool, error) {
					return ledger.PayoutResult{}, false, tc.err
				},
			}
			srv := NewServer(svc, nil)
			rec := doRequest(t, srv, http.MethodPost, "/v1/wallets/wlt_x/payout",
				`{"idempotency_key":"k1","amount":25000,"currency":"NGN","destination_bank":"044","account_number":"0123456789"}`)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			e := decodeError(t, rec)
			if e.Error != tc.wantCode {
				t.Fatalf("error = %q, want %q", e.Error, tc.wantCode)
			}
		})
	}
}

func TestInsufficientFundsBodyIncludesBalance(t *testing.T) {
	svc := &fakeService{
		payoutFn: func(context.Context, string, ledger.PayoutRequest) (ledger.PayoutResult, bool, error) {
			return ledger.PayoutResult{}, false, ledger.ErrInsufficientFunds{WalletID: "wlt_x", Balance: 15000, Requested: 25000}
		},
	}
	srv := NewServer(svc, nil)
	rec := doRequest(t, srv, http.MethodPost, "/v1/wallets/wlt_x/payout",
		`{"idempotency_key":"k1","amount":25000,"currency":"NGN","destination_bank":"044","account_number":"0123456789"}`)

	e := decodeError(t, rec)
	if e.Balance == nil || *e.Balance != 15000 {
		t.Fatalf("balance in body = %v, want 15000", e.Balance)
	}
	if e.WalletID != "wlt_x" {
		t.Fatalf("wallet_id in body = %q", e.WalletID)
	}
}

func TestValidation(t *testing.T) {
	// The service must never be called when validation fails.
	svc := &fakeService{
		fundFn: func(context.Context, string, ledger.FundRequest) (ledger.FundResult, bool, error) {
			t.Fatal("service should not be called on invalid input")
			return ledger.FundResult{}, false, nil
		},
		payoutFn: func(context.Context, string, ledger.PayoutRequest) (ledger.PayoutResult, bool, error) {
			t.Fatal("service should not be called on invalid input")
			return ledger.PayoutResult{}, false, nil
		},
	}
	srv := NewServer(svc, nil)

	tests := []struct {
		name string
		path string
		body string
	}{
		{"missing idempotency_key", "/v1/wallets/w/fund", `{"amount":100,"currency":"NGN"}`},
		{"zero amount", "/v1/wallets/w/fund", `{"idempotency_key":"k","amount":0,"currency":"NGN"}`},
		{"negative amount", "/v1/wallets/w/fund", `{"idempotency_key":"k","amount":-5,"currency":"NGN"}`},
		{"fractional amount", "/v1/wallets/w/fund", `{"idempotency_key":"k","amount":100.5,"currency":"NGN"}`},
		{"bad currency", "/v1/wallets/w/fund", `{"idempotency_key":"k","amount":100,"currency":"naira"}`},
		{"malformed json", "/v1/wallets/w/fund", `{"idempotency_key":`},
		{"empty body", "/v1/wallets/w/fund", ``},
		{"unknown field", "/v1/wallets/w/fund", `{"idempotency_key":"k","amount":100,"currency":"NGN","oops":1}`},
		{"payout missing destination_bank", "/v1/wallets/w/payout", `{"idempotency_key":"k","amount":100,"currency":"NGN","account_number":"012"}`},
		{"payout missing account_number", "/v1/wallets/w/payout", `{"idempotency_key":"k","amount":100,"currency":"NGN","destination_bank":"044"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, tc.path, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if e := decodeError(t, rec); e.Error != "validation_error" {
				t.Fatalf("error = %q, want validation_error", e.Error)
			}
		})
	}
}
