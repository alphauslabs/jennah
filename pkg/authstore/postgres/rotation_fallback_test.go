package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/google/uuid"
)

func TestPostgresRotationFallbackWithoutColumn(t *testing.T) {
	pool := pgtest.Open(t, ControlPlaneDDL...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE sessions DROP COLUMN rotated_at`); err != nil {
		t.Fatalf("drop rotated_at: %v", err)
	}

	var (
		mu      sync.Mutex
		nowTime = time.Now().UTC().Truncate(time.Microsecond)
	)
	st := New(pool)
	st.SetClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return nowTime
	})
	advance := func(d time.Duration) {
		mu.Lock()
		nowTime = nowTime.Add(d)
		mu.Unlock()
	}

	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: "g-pgfb-" + uuid.NewString(),
		Email: "pgfb-" + uuid.NewString() + "@example.com", EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}

	// Without the column, VerifySession and RotateSession delete oldHash at once.
	old1 := "pgfb-old1-" + uuid.NewString()
	new1 := "pgfb-new1-" + uuid.NewString()
	if err := st.CreateSession(ctx, old1, acc.UserID, acc.ActiveEnterpriseID, nowTime.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession(old1): %v", err)
	}
	if _, err := st.VerifySession(ctx, old1, nowTime); err != nil {
		t.Fatalf("VerifySession(old1 before rotate): %v", err)
	}
	if err := st.RotateSession(ctx, old1, new1, acc.ActiveEnterpriseID, nowTime); err != nil {
		t.Fatalf("RotateSession(old1): %v", err)
	}
	if _, err := st.VerifySession(ctx, old1, nowTime); !errors.Is(err, authstore.ErrSessionInvalid) {
		t.Fatalf("VerifySession(old1 after rotate without column) err = %v, want ErrSessionInvalid", err)
	}
	if err := st.RotateSession(ctx, old1, "pgfb-x1-"+uuid.NewString(), acc.ActiveEnterpriseID, nowTime); !errors.Is(err, authstore.ErrSessionInvalid) {
		t.Fatalf("RotateSession(old1 reuse without column) err = %v, want ErrSessionInvalid", err)
	}

	// Add the column live.
	if _, err := pool.Exec(ctx, `ALTER TABLE sessions ADD COLUMN rotated_at TIMESTAMPTZ`); err != nil {
		t.Fatalf("add rotated_at: %v", err)
	}

	// At +4m, absence is still cached, so rotation still deletes oldHash immediately.
	advance(4 * time.Minute)
	old2 := "pgfb-old2-" + uuid.NewString()
	new2 := "pgfb-new2-" + uuid.NewString()
	if err := st.CreateSession(ctx, old2, acc.UserID, acc.ActiveEnterpriseID, nowTime.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession(old2): %v", err)
	}
	if err := st.RotateSession(ctx, old2, new2, acc.ActiveEnterpriseID, nowTime); err != nil {
		t.Fatalf("RotateSession(old2 at +4m): %v", err)
	}
	if _, err := st.VerifySession(ctx, old2, nowTime); !errors.Is(err, authstore.ErrSessionInvalid) {
		t.Fatalf("VerifySession(old2 at +4m while cached missing) err = %v, want ErrSessionInvalid", err)
	}

	// Past +5m, the store re-checks information_schema and enables grace without restart.
	advance(2 * time.Minute)
	old3 := "pgfb-old3-" + uuid.NewString()
	new3 := "pgfb-new3-" + uuid.NewString()
	if err := st.CreateSession(ctx, old3, acc.UserID, acc.ActiveEnterpriseID, nowTime.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession(old3): %v", err)
	}
	if err := st.RotateSession(ctx, old3, new3, acc.ActiveEnterpriseID, nowTime); err != nil {
		t.Fatalf("RotateSession(old3 at +6m): %v", err)
	}
	if _, err := st.VerifySession(ctx, old3, nowTime.Add(5*time.Second)); err != nil {
		t.Fatalf("VerifySession(old3 inside grace after live migration): %v", err)
	}
	if err := st.RotateSession(ctx, old3, "pgfb-new3b-"+uuid.NewString(), acc.ActiveEnterpriseID, nowTime.Add(5*time.Second)); err != nil {
		t.Fatalf("RotateSession(old3 inside grace after live migration): %v", err)
	}
}
