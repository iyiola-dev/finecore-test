package ledger

import "time"

// Operation identifies the type of money movement. Idempotency keys are
// scoped per operation, so the same key string is independent across them.
type Operation string

const (
	OpFund   Operation = "fund"
	OpPayout Operation = "payout"
)

// Ledger account identifiers. Wallet accounts are namespaced per wallet;
// system accounts are well-known singletons.
const (
	AccountSettlement     = "system:settlement"      // pooled bank settlement (asset)
	AccountPayoutClearing = "system:payout_clearing" // outbound funds awaiting dispatch
)

// WalletAccount returns the ledger account name for a wallet's liability bucket.
func WalletAccount(walletID string) string { return "wallet:" + walletID }

// Wallet is a merchant's virtual balance.
type Wallet struct {
	ID         string
	MerchantID string
	Currency   string
	Balance    int64 // smallest unit (kobo)
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// FundRequest is the validated input to a wallet funding operation.
type FundRequest struct {
	IdempotencyKey string
	Amount         int64 // smallest unit, > 0
	Currency       string
	Description    string
}

// FundResult is returned to the caller (and stored for idempotent replay).
type FundResult struct {
	WalletID      string `json:"wallet_id"`
	Currency      string `json:"currency"`
	Amount        int64  `json:"amount"`
	Balance       int64  `json:"balance"`
	TransactionID string `json:"transaction_id"`
	Status        string `json:"status"`
}

// PayoutRequest is the validated input to a payout operation.
type PayoutRequest struct {
	IdempotencyKey  string
	Amount          int64 // smallest unit, > 0
	Currency        string
	DestinationBank string
	AccountNumber   string
	Description     string
}

// PayoutResult is returned to the caller (and stored for idempotent replay).
type PayoutResult struct {
	DisbursementID string `json:"disbursement_id"`
	WalletID       string `json:"wallet_id"`
	Currency       string `json:"currency"`
	Amount         int64  `json:"amount"`
	Balance        int64  `json:"balance"`
	Status         string `json:"status"`
	TransactionID  string `json:"transaction_id"`
}
