package ledger

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// These are integration tests: they need a real Postgres with the schema
// applied. Start one with `make db-up`, then run `make test`. Without
// TEST_DATABASE_URL set they skip, so `go test ./...` stays green anywhere.

func testStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB integration test")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.MaxConns = 10
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := pool.Ping(context.Background()); err != nil {
		pool.Close()
		t.Fatalf("ping (is the schema migrated? run `make db-up`): %v", err)
	}
	t.Cleanup(pool.Close)
	return NewStore(pool), pool
}

// seedWallet inserts a fresh wallet with a unique id so tests don't collide.
func seedWallet(t *testing.T, pool *pgxpool.Pool, currency string, balance int64) string {
	t.Helper()
	id := "wlt_test_" + uuid.NewString()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO wallets (id, merchant_id, currency, balance) VALUES ($1, $2, $3, $4)`,
		id, "mrc_test", currency, balance)
	if err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	return id
}

func walletBalance(t *testing.T, pool *pgxpool.Pool, walletID string) int64 {
	t.Helper()
	var bal int64
	if err := pool.QueryRow(context.Background(),
		`SELECT balance FROM wallets WHERE id = $1`, walletID).Scan(&bal); err != nil {
		t.Fatalf("read balance: %v", err)
	}
	return bal
}

func countRows(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// assertDoubleEntry verifies the transaction has a balanced debit/credit pair.
func assertDoubleEntry(t *testing.T, pool *pgxpool.Pool, txnID string, wantAmount int64) {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT direction, amount FROM ledger_entries WHERE transaction_id = $1 ORDER BY direction`, txnID)
	if err != nil {
		t.Fatalf("query ledger: %v", err)
	}
	defer rows.Close()

	var debit, credit int64
	var entries int
	for rows.Next() {
		var dir string
		var amt int64
		if err := rows.Scan(&dir, &amt); err != nil {
			t.Fatalf("scan ledger: %v", err)
		}
		entries++
		switch dir {
		case "debit":
			debit += amt
		case "credit":
			credit += amt
		}
	}
	if entries != 2 {
		t.Fatalf("expected 2 ledger entries, got %d", entries)
	}
	if debit != credit {
		t.Fatalf("ledger not balanced: debit %d != credit %d", debit, credit)
	}
	if debit != wantAmount {
		t.Fatalf("ledger amount = %d, want %d", debit, wantAmount)
	}
}

func TestFund_CreditsAndRecordsBalancedLedger(t *testing.T) {
	store, pool := testStore(t)
	ctx := context.Background()
	w := seedWallet(t, pool, "NGN", 0)

	res, replayed, err := store.Fund(ctx, w, FundRequest{
		IdempotencyKey: "fund-" + uuid.NewString(),
		Amount:         50000,
		Currency:       "NGN",
		Description:    "Customer payment - Order #4821",
	})
	if err != nil {
		t.Fatalf("fund: %v", err)
	}
	if replayed {
		t.Fatal("first call must not be a replay")
	}
	if res.Balance != 50000 {
		t.Fatalf("returned balance = %d, want 50000", res.Balance)
	}
	if got := walletBalance(t, pool, w); got != 50000 {
		t.Fatalf("persisted balance = %d, want 50000", got)
	}
	assertDoubleEntry(t, pool, res.TransactionID, 50000)
}

func TestFund_IdempotentReplay_NoDoubleCredit(t *testing.T) {
	store, pool := testStore(t)
	ctx := context.Background()
	w := seedWallet(t, pool, "NGN", 0)
	key := "fund-" + uuid.NewString()
	req := FundRequest{IdempotencyKey: key, Amount: 50000, Currency: "NGN"}

	first, _, err := store.Fund(ctx, w, req)
	if err != nil {
		t.Fatalf("first fund: %v", err)
	}
	second, replayed, err := store.Fund(ctx, w, req)
	if err != nil {
		t.Fatalf("second fund: %v", err)
	}
	if !replayed {
		t.Fatal("second call with same key must be a replay")
	}
	if first != second {
		t.Fatalf("replay result differs: %+v vs %+v", first, second)
	}
	if got := walletBalance(t, pool, w); got != 50000 {
		t.Fatalf("balance = %d, want 50000 (credited exactly once)", got)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM ledger_entries WHERE wallet_id = $1`, w); n != 2 {
		t.Fatalf("ledger entries = %d, want 2 (single fund event)", n)
	}
}

func TestPayout_DebitsAndWritesPendingDisbursement(t *testing.T) {
	store, pool := testStore(t)
	ctx := context.Background()
	w := seedWallet(t, pool, "NGN", 100000)

	res, replayed, err := store.Payout(ctx, w, PayoutRequest{
		IdempotencyKey:  "payout-" + uuid.NewString(),
		Amount:          25000,
		Currency:        "NGN",
		DestinationBank: "044",
		AccountNumber:   "0123456789",
		Description:     "Weekly settlement",
	})
	if err != nil {
		t.Fatalf("payout: %v", err)
	}
	if replayed {
		t.Fatal("first call must not be a replay")
	}
	if res.Balance != 75000 {
		t.Fatalf("returned balance = %d, want 75000", res.Balance)
	}
	if res.Status != "pending" {
		t.Fatalf("status = %q, want pending", res.Status)
	}
	if got := walletBalance(t, pool, w); got != 75000 {
		t.Fatalf("persisted balance = %d, want 75000", got)
	}

	var status string
	var amount int64
	if err := pool.QueryRow(ctx,
		`SELECT status, amount FROM disbursements WHERE id = $1`, res.DisbursementID).Scan(&status, &amount); err != nil {
		t.Fatalf("read disbursement: %v", err)
	}
	if status != "pending" || amount != 25000 {
		t.Fatalf("disbursement = (%s, %d), want (pending, 25000)", status, amount)
	}
	assertDoubleEntry(t, pool, res.TransactionID, 25000)
}

func TestPayout_InsufficientFunds_NoWritesAndRetriable(t *testing.T) {
	store, pool := testStore(t)
	ctx := context.Background()
	w := seedWallet(t, pool, "NGN", 15000)
	key := "payout-" + uuid.NewString()

	_, _, err := store.Payout(ctx, w, PayoutRequest{
		IdempotencyKey:  key,
		Amount:          25000,
		Currency:        "NGN",
		DestinationBank: "044",
		AccountNumber:   "0123456789",
	})

	var insufficient ErrInsufficientFunds
	if !errors.As(err, &insufficient) {
		t.Fatalf("err = %v, want ErrInsufficientFunds", err)
	}
	if insufficient.Balance != 15000 || insufficient.Requested != 25000 {
		t.Fatalf("err details = (%d, %d), want (15000, 25000)", insufficient.Balance, insufficient.Requested)
	}
	if got := walletBalance(t, pool, w); got != 15000 {
		t.Fatalf("balance = %d, want unchanged 15000", got)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM disbursements WHERE wallet_id = $1`, w); n != 0 {
		t.Fatalf("disbursements = %d, want 0", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM ledger_entries WHERE wallet_id = $1`, w); n != 0 {
		t.Fatalf("ledger entries = %d, want 0", n)
	}
	// The key must NOT be persisted on failure, so the caller can retry.
	if n := countRows(t, pool, `SELECT count(*) FROM idempotency_keys WHERE operation = 'payout' AND idempotency_key = $1`, key); n != 0 {
		t.Fatalf("idempotency rows = %d, want 0 (failure must be retriable)", n)
	}
}

func TestPayout_IdempotentReplay_NoDoubleDebit(t *testing.T) {
	store, pool := testStore(t)
	ctx := context.Background()
	w := seedWallet(t, pool, "NGN", 100000)
	req := PayoutRequest{
		IdempotencyKey:  "payout-" + uuid.NewString(),
		Amount:          25000,
		Currency:        "NGN",
		DestinationBank: "044",
		AccountNumber:   "0123456789",
	}

	first, _, err := store.Payout(ctx, w, req)
	if err != nil {
		t.Fatalf("first payout: %v", err)
	}
	second, replayed, err := store.Payout(ctx, w, req)
	if err != nil {
		t.Fatalf("second payout: %v", err)
	}
	if !replayed {
		t.Fatal("second call must be a replay")
	}
	if first != second {
		t.Fatalf("replay result differs: %+v vs %+v", first, second)
	}
	if got := walletBalance(t, pool, w); got != 75000 {
		t.Fatalf("balance = %d, want 75000 (debited exactly once)", got)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM disbursements WHERE wallet_id = $1`, w); n != 1 {
		t.Fatalf("disbursements = %d, want 1", n)
	}
}

func TestPayout_CurrencyMismatch(t *testing.T) {
	store, pool := testStore(t)
	ctx := context.Background()
	w := seedWallet(t, pool, "NGN", 100000)

	_, _, err := store.Payout(ctx, w, PayoutRequest{
		IdempotencyKey:  "payout-" + uuid.NewString(),
		Amount:          1000,
		Currency:        "USD",
		DestinationBank: "044",
		AccountNumber:   "0123456789",
	})
	var mismatch ErrCurrencyMismatch
	if !errors.As(err, &mismatch) {
		t.Fatalf("err = %v, want ErrCurrencyMismatch", err)
	}
}

func TestFund_WalletNotFound(t *testing.T) {
	store, _ := testStore(t)
	ctx := context.Background()

	_, _, err := store.Fund(ctx, "wlt_does_not_exist", FundRequest{
		IdempotencyKey: "fund-" + uuid.NewString(),
		Amount:         1000,
		Currency:       "NGN",
	})
	var notFound ErrWalletNotFound
	if !errors.As(err, &notFound) {
		t.Fatalf("err = %v, want ErrWalletNotFound", err)
	}
}

// TestConcurrentPayouts_BalanceFloor fires several payouts that each want the
// entire balance, with distinct keys. Exactly one must win; the balance must
// never go negative.
func TestConcurrentPayouts_BalanceFloor(t *testing.T) {
	store, pool := testStore(t)
	ctx := context.Background()
	w := seedWallet(t, pool, "NGN", 25000)

	const n = 8
	run := uuid.NewString()
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, errs[i] = store.Payout(ctx, w, PayoutRequest{
				IdempotencyKey:  fmt.Sprintf("conc-%s-%d", run, i),
				Amount:          25000,
				Currency:        "NGN",
				DestinationBank: "044",
				AccountNumber:   "0123456789",
			})
		}(i)
	}
	wg.Wait()

	var successes, insufficient int
	for _, err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.As(err, new(ErrInsufficientFunds)):
			insufficient++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("successes = %d, want exactly 1", successes)
	}
	if insufficient != n-1 {
		t.Fatalf("insufficient = %d, want %d", insufficient, n-1)
	}
	if got := walletBalance(t, pool, w); got != 0 {
		t.Fatalf("final balance = %d, want 0 (and never negative)", got)
	}
	if c := countRows(t, pool, `SELECT count(*) FROM disbursements WHERE wallet_id = $1`, w); c != 1 {
		t.Fatalf("disbursements = %d, want 1", c)
	}
}

// TestConcurrentSameKeyFund_CreditsOnce sends the same idempotency key
// concurrently. The wallet must be credited exactly once.
func TestConcurrentSameKeyFund_CreditsOnce(t *testing.T) {
	store, pool := testStore(t)
	ctx := context.Background()
	w := seedWallet(t, pool, "NGN", 0)
	key := "race-" + uuid.NewString()

	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	replays := 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, replayed, err := store.Fund(ctx, w, FundRequest{
				IdempotencyKey: key, Amount: 50000, Currency: "NGN",
			})
			if err != nil {
				t.Errorf("fund: %v", err)
				return
			}
			if replayed {
				mu.Lock()
				replays++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if got := walletBalance(t, pool, w); got != 50000 {
		t.Fatalf("balance = %d, want 50000 (credited exactly once)", got)
	}
	if c := countRows(t, pool, `SELECT count(*) FROM ledger_entries WHERE wallet_id = $1`, w); c != 2 {
		t.Fatalf("ledger entries = %d, want 2 (one fund event)", c)
	}
	if replays != n-1 {
		t.Fatalf("replays = %d, want %d", replays, n-1)
	}
}
