package store

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Runs against a migrated database given by PMS_TEST_DATABASE_URL, whose
// search_path reaches the PMS schema (e.g. "dbname=pms_test search_path=pms").
// Skipped when unset.
func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("PMS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("PMS_TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return New(pool)
}

func TestLoginThrottleShared(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	key := "test|" + time.Now().Format(time.RFC3339Nano)
	t.Cleanup(func() { _ = st.LoginReset(ctx, key) })

	// every instance writes the same row: the 5th failure, from anywhere, locks
	for i := range 4 {
		if err := st.LoginFailed(ctx, key, 5, time.Minute, time.Minute); err != nil {
			t.Fatal(err)
		}
		if wait, _ := st.LoginBlockedFor(ctx, key); wait != 0 {
			t.Fatalf("blocked after %d failures", i+1)
		}
	}
	if err := st.LoginFailed(ctx, key, 5, time.Minute, time.Minute); err != nil {
		t.Fatal(err)
	}
	wait, err := st.LoginBlockedFor(ctx, key, "other|key")
	if err != nil || wait < 50*time.Second || wait > time.Minute {
		t.Fatalf("want ~1m lock after 5 failures, got %v (%v)", wait, err)
	}
	if err := st.LoginReset(ctx, key); err != nil {
		t.Fatal(err)
	}
	if wait, _ := st.LoginBlockedFor(ctx, key); wait != 0 {
		t.Fatalf("still blocked after reset: %v", wait)
	}

	// an expired window starts counting again
	if _, err := st.Pool.Exec(ctx, `INSERT INTO login_attempts(key, failures, first_at) VALUES ($1, 4, now() - interval '10 minutes')`, key); err != nil {
		t.Fatal(err)
	}
	if err := st.LoginFailed(ctx, key, 5, time.Minute, time.Minute); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = st.Pool.QueryRow(ctx, `SELECT failures FROM login_attempts WHERE key=$1`, key).Scan(&n)
	if wait, _ := st.LoginBlockedFor(ctx, key); wait != 0 || n != 1 {
		t.Fatalf("expired window not reset: failures=%d wait=%v", n, wait)
	}
}
