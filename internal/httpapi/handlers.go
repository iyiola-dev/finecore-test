package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/finecore/embedded-wallet/internal/ledger"
)

// maxBodyBytes caps request bodies; these payloads are tiny.
const maxBodyBytes = 1 << 20 // 1 MiB

var currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

// fundRequestBody mirrors the POST /fund JSON payload.
type fundRequestBody struct {
	IdempotencyKey string `json:"idempotency_key"`
	Amount         int64  `json:"amount"`
	Currency       string `json:"currency"`
	Description    string `json:"description"`
}

// payoutRequestBody mirrors the POST /payout JSON payload.
type payoutRequestBody struct {
	IdempotencyKey  string `json:"idempotency_key"`
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	DestinationBank string `json:"destination_bank"`
	AccountNumber   string `json:"account_number"`
	Description     string `json:"description"`
}

func (s *Server) handleFund(w http.ResponseWriter, r *http.Request) {
	walletID := chi.URLParam(r, "wallet_id")

	var body fundRequestBody
	if msg, ok := decodeJSON(w, r, &body); !ok {
		validationError(w, msg)
		return
	}
	if msg, ok := validateMoney(body.IdempotencyKey, body.Amount, body.Currency); !ok {
		validationError(w, msg)
		return
	}

	result, replayed, err := s.svc.Fund(r.Context(), walletID, ledger.FundRequest{
		IdempotencyKey: body.IdempotencyKey,
		Amount:         body.Amount,
		Currency:       strings.ToUpper(body.Currency),
		Description:    body.Description,
	})
	if err != nil {
		s.respondServiceError(w, r, err)
		return
	}

	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handlePayout(w http.ResponseWriter, r *http.Request) {
	walletID := chi.URLParam(r, "wallet_id")

	var body payoutRequestBody
	if msg, ok := decodeJSON(w, r, &body); !ok {
		validationError(w, msg)
		return
	}
	if msg, ok := validateMoney(body.IdempotencyKey, body.Amount, body.Currency); !ok {
		validationError(w, msg)
		return
	}
	if strings.TrimSpace(body.DestinationBank) == "" {
		validationError(w, "destination_bank is required")
		return
	}
	if strings.TrimSpace(body.AccountNumber) == "" {
		validationError(w, "account_number is required")
		return
	}

	result, replayed, err := s.svc.Payout(r.Context(), walletID, ledger.PayoutRequest{
		IdempotencyKey:  body.IdempotencyKey,
		Amount:          body.Amount,
		Currency:        strings.ToUpper(body.Currency),
		DestinationBank: strings.TrimSpace(body.DestinationBank),
		AccountNumber:   strings.TrimSpace(body.AccountNumber),
		Description:     body.Description,
	})
	if err != nil {
		s.respondServiceError(w, r, err)
		return
	}

	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
		// A replay returns the original outcome (HTTP 200) rather than 201,
		// since no new resource is created on this call.
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

// decodeJSON reads and strictly decodes the request body. It returns a
// human-readable message and ok=false on any malformed input.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) (string, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		var typeErr *json.UnmarshalTypeError
		var syntaxErr *json.SyntaxError
		switch {
		case errors.Is(err, io.EOF):
			return "request body is empty", false
		case errors.As(err, &typeErr):
			if typeErr.Field != "" {
				return "field " + typeErr.Field + " has the wrong type (expected " + typeErr.Type.String() + ")", false
			}
			return "request body has a field with the wrong type", false
		case errors.As(err, &syntaxErr):
			return "request body is not valid JSON", false
		default:
			return "request body is not valid JSON: " + err.Error(), false
		}
	}

	// Reject trailing data (e.g. two JSON objects).
	if dec.More() {
		return "request body must contain a single JSON object", false
	}
	return "", true
}

// validateMoney checks the fields common to both operations.
func validateMoney(idempotencyKey string, amount int64, currency string) (string, bool) {
	if strings.TrimSpace(idempotencyKey) == "" {
		return "idempotency_key is required", false
	}
	if amount <= 0 {
		return "amount must be a positive integer in the smallest currency unit", false
	}
	if !currencyRE.MatchString(strings.ToUpper(currency)) {
		return "currency must be a 3-letter ISO 4217 code", false
	}
	return "", true
}
