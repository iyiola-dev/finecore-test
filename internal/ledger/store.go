package ledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store owns all persistence and the transactional money-movement logic.
// It is the single place where balances, ledger entries, disbursements and
// idempotency records are written, always inside one transaction.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore wraps a pgx pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Ping checks database connectivity (used by the health endpoint).
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Fund credits a wallet and records the double-entry ledger atomically.
//
// It returns the result, whether the call was an idempotent replay of a prior
// request, and an error. On any business-rule failure the whole transaction
// (including the idempotency claim) is rolled back so the key can be retried.
func (s *Store) Fund(ctx context.Context, walletID string, req FundRequest) (FundResult, bool, error) {
	var (
		result   FundResult
		replayed bool
	)

	err := s.inTx(ctx, func(tx pgx.Tx) error {
		// 1. Claim the idempotency key. The UNIQUE(operation, key) constraint
		//    serialises concurrent same-key requests: the second INSERT blocks
		//    until the first commits, then sees the conflict and returns no row.
		claimed, err := claimIdempotencyKey(ctx, tx, OpFund, req.IdempotencyKey, walletID)
		if err != nil {
			return err
		}
		if !claimed {
			replayed = true
			return loadReplay(ctx, tx, OpFund, req.IdempotencyKey, &result)
		}

		// 2. Lock the wallet for the lifetime of the transaction.
		w, err := lockWallet(ctx, tx, walletID)
		if err != nil {
			return err
		}
		if w.Currency != req.Currency {
			return ErrCurrencyMismatch{WalletID: walletID, Wallet: w.Currency, Request: req.Currency}
		}

		// 3. Credit the wallet's materialised balance.
		var newBalance int64
		if err := tx.QueryRow(ctx,
			`UPDATE wallets SET balance = balance + $1, updated_at = now() WHERE id = $2 RETURNING balance`,
			req.Amount, walletID,
		).Scan(&newBalance); err != nil {
			return fmt.Errorf("credit wallet: %w", err)
		}

		// 4. Double-entry: debit settlement (asset in), credit wallet (liability up).
		txnID := uuid.New()
		if err := insertEntryPair(ctx, tx, txnID, OpFund, req.Amount, w.Currency, walletID,
			AccountSettlement, WalletAccount(walletID)); err != nil {
			return err
		}

		// 5. Persist the response so future replays are byte-for-byte identical.
		result = FundResult{
			WalletID:      walletID,
			Currency:      w.Currency,
			Amount:        req.Amount,
			Balance:       newBalance,
			TransactionID: txnID.String(),
			Status:        "completed",
		}
		return saveResponse(ctx, tx, OpFund, req.IdempotencyKey, txnID, result)
	})
	if err != nil {
		return FundResult{}, false, err
	}
	return result, replayed, nil
}

// Payout debits a wallet, records the ledger entries and writes a pending
// disbursement, all atomically. Returns the result and whether it was a replay.
func (s *Store) Payout(ctx context.Context, walletID string, req PayoutRequest) (PayoutResult, bool, error) {
	var (
		result   PayoutResult
		replayed bool
	)

	err := s.inTx(ctx, func(tx pgx.Tx) error {
		// 1. Claim the idempotency key (see Fund for the concurrency rationale).
		claimed, err := claimIdempotencyKey(ctx, tx, OpPayout, req.IdempotencyKey, walletID)
		if err != nil {
			return err
		}
		if !claimed {
			replayed = true
			return loadReplay(ctx, tx, OpPayout, req.IdempotencyKey, &result)
		}

		// 2. Lock the wallet.
		w, err := lockWallet(ctx, tx, walletID)
		if err != nil {
			return err
		}
		if w.Currency != req.Currency {
			return ErrCurrencyMismatch{WalletID: walletID, Wallet: w.Currency, Request: req.Currency}
		}

		// 3. Enforce the balance floor before touching anything.
		if w.Balance < req.Amount {
			return ErrInsufficientFunds{WalletID: walletID, Balance: w.Balance, Requested: req.Amount}
		}

		// 4. Debit the wallet. The CHECK (balance >= 0) is a backstop in case a
		//    concurrent path ever slipped past the in-code guard above.
		var newBalance int64
		if err := tx.QueryRow(ctx,
			`UPDATE wallets SET balance = balance - $1, updated_at = now() WHERE id = $2 RETURNING balance`,
			req.Amount, walletID,
		).Scan(&newBalance); err != nil {
			if isCheckViolation(err, "wallets_balance_nonneg") {
				return ErrInsufficientFunds{WalletID: walletID, Balance: w.Balance, Requested: req.Amount}
			}
			return fmt.Errorf("debit wallet: %w", err)
		}

		// 5. Double-entry: debit wallet (liability down), credit payout clearing.
		txnID := uuid.New()
		if err := insertEntryPair(ctx, tx, txnID, OpPayout, req.Amount, w.Currency, walletID,
			WalletAccount(walletID), AccountPayoutClearing); err != nil {
			return err
		}

		// 6. Write the disbursement instruction for the downstream worker.
		disbID := newDisbursementID()
		if _, err := tx.Exec(ctx, `
			INSERT INTO disbursements
				(id, wallet_id, transaction_id, amount, currency, destination_bank, account_number, description, status)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending')`,
			disbID, walletID, txnID.String(), req.Amount, w.Currency,
			req.DestinationBank, req.AccountNumber, nullIfEmpty(req.Description),
		); err != nil {
			return fmt.Errorf("write disbursement: %w", err)
		}

		// 7. Persist the response for idempotent replay.
		result = PayoutResult{
			DisbursementID: disbID,
			WalletID:       walletID,
			Currency:       w.Currency,
			Amount:         req.Amount,
			Balance:        newBalance,
			Status:         "pending",
			TransactionID:  txnID.String(),
		}
		return saveResponse(ctx, tx, OpPayout, req.IdempotencyKey, txnID, result)
	})
	if err != nil {
		return PayoutResult{}, false, err
	}
	return result, replayed, nil
}

// --- transaction helpers -------------------------------------------------

// inTx runs fn inside a transaction, committing on success and rolling back on
// any error. The deferred rollback is a no-op once the commit succeeds.
func (s *Store) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

// claimIdempotencyKey attempts to insert the key. It returns true if this call
// won the claim (and should do the work), or false if the key already exists
// and committed (the caller should replay the stored response).
func claimIdempotencyKey(ctx context.Context, tx pgx.Tx, op Operation, key, walletID string) (bool, error) {
	var id int64
	err := tx.QueryRow(ctx, `
		INSERT INTO idempotency_keys (operation, idempotency_key, wallet_id)
		VALUES ($1, $2, $3)
		ON CONFLICT (operation, idempotency_key) DO NOTHING
		RETURNING id`,
		string(op), key, walletID,
	).Scan(&id)

	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim idempotency key: %w", err)
	}
	return true, nil
}

// loadReplay reads the stored response body for an already-used key and decodes
// it into out (a *FundResult or *PayoutResult).
func loadReplay(ctx context.Context, tx pgx.Tx, op Operation, key string, out any) error {
	var raw []byte
	if err := tx.QueryRow(ctx,
		`SELECT response_body FROM idempotency_keys WHERE operation = $1 AND idempotency_key = $2`,
		string(op), key,
	).Scan(&raw); err != nil {
		return fmt.Errorf("load idempotent response: %w", err)
	}
	if len(raw) == 0 {
		return fmt.Errorf("idempotency key %q has no stored response", key)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode idempotent response: %w", err)
	}
	return nil
}

// saveResponse stores the operation's result so replays return it verbatim.
func saveResponse(ctx context.Context, tx pgx.Tx, op Operation, key string, txnID uuid.UUID, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE idempotency_keys
		SET response_body = $1::jsonb, transaction_id = $2
		WHERE operation = $3 AND idempotency_key = $4`,
		string(raw), txnID.String(), string(op), key,
	); err != nil {
		return fmt.Errorf("save idempotent response: %w", err)
	}
	return nil
}

// lockWallet selects the wallet FOR UPDATE, serialising balance mutations.
func lockWallet(ctx context.Context, tx pgx.Tx, walletID string) (Wallet, error) {
	var w Wallet
	err := tx.QueryRow(ctx,
		`SELECT id, merchant_id, currency, balance FROM wallets WHERE id = $1 FOR UPDATE`,
		walletID,
	).Scan(&w.ID, &w.MerchantID, &w.Currency, &w.Balance)

	if errors.Is(err, pgx.ErrNoRows) {
		return Wallet{}, ErrWalletNotFound{WalletID: walletID}
	}
	if err != nil {
		return Wallet{}, fmt.Errorf("lock wallet: %w", err)
	}
	return w, nil
}

// insertEntryPair writes the balanced debit/credit pair for one event. Both
// rows share a transaction_id and amount, so the transaction nets to zero.
func insertEntryPair(ctx context.Context, tx pgx.Tx, txnID uuid.UUID, op Operation, amount int64, currency, walletID, debitAccount, creditAccount string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries
			(transaction_id, entry_type, account, direction, amount, currency, wallet_id)
		VALUES
			($1, $2, $3, 'debit',  $5, $6, $7),
			($1, $2, $4, 'credit', $5, $6, $7)`,
		txnID.String(), string(op), debitAccount, creditAccount, amount, currency, walletID,
	)
	if err != nil {
		return fmt.Errorf("insert ledger entries: %w", err)
	}
	return nil
}

// --- small helpers -------------------------------------------------------

func isCheckViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23514" && pgErr.ConstraintName == constraint
	}
	return false
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func newDisbursementID() string { return "dsb_" + randHex(12) }

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand should never fail; fall back to a uuid-derived value.
		return "dsb_fallback_" + uuid.NewString()
	}
	return hex.EncodeToString(b)
}
