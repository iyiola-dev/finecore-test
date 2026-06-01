package ledger

import "fmt"

// Domain errors returned by the Store. The HTTP layer maps these to
// structured JSON responses and the correct status codes; they are never
// surfaced as 500s.
//
// They are implemented as concrete types (rather than sentinel values) where
// they carry context the API needs to echo back to the caller, e.g. the
// wallet balance on an insufficient-funds failure.

// ErrWalletNotFound is returned when the target wallet does not exist.
type ErrWalletNotFound struct {
	WalletID string
}

func (e ErrWalletNotFound) Error() string {
	return fmt.Sprintf("wallet %q not found", e.WalletID)
}

// ErrCurrencyMismatch is returned when the request currency differs from the
// wallet's currency.
type ErrCurrencyMismatch struct {
	WalletID string
	Wallet   string // wallet currency
	Request  string // request currency
}

func (e ErrCurrencyMismatch) Error() string {
	return fmt.Sprintf("wallet %q is denominated in %s, request used %s", e.WalletID, e.Wallet, e.Request)
}

// ErrInsufficientFunds is returned when a payout exceeds the wallet balance.
type ErrInsufficientFunds struct {
	WalletID  string
	Balance   int64 // current balance, smallest unit
	Requested int64 // requested amount, smallest unit
}

func (e ErrInsufficientFunds) Error() string {
	return fmt.Sprintf("wallet balance %d is less than requested %d", e.Balance, e.Requested)
}
