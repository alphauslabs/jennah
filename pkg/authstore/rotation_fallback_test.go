package authstore_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/google/uuid"
)

func TestSpannerRotationFallbackWithoutColumn(t *testing.T) {
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping Spanner fallback test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("database admin client: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	parent := "projects/test-project/instances/test-instance"
	dbName := "authstore_rot_fb"
	dbPath := parent + "/databases/" + dbName
	_ = admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	op, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE " + dbName,
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("create database wait: %v", err)
	}

	const addRotatedAt = "ALTER TABLE Sessions ADD COLUMN IF NOT EXISTS RotatedAt TIMESTAMP"
	var stmts []string
	for _, stmt := range authstore.DDL {
		if strings.Contains(stmt, "RotatedAt") {
			continue
		}
		stmts = append(stmts, stmt)
	}
	ddlOp, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
		Database:   dbPath,
		Statements: stmts,
	})
	if err != nil {
		t.Fatalf("apply DDL without RotatedAt: %v", err)
	}
	if err := ddlOp.Wait(ctx); err != nil {
		t.Fatalf("apply DDL wait: %v", err)
	}

	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)

	var (
		mu      sync.Mutex
		nowTime = time.Now().UTC().Truncate(time.Microsecond)
	)
	st := authstore.New(sc)
	st.SetReadMaxStaleness(0)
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
		Provider: "google", ProviderUID: "g-fb-" + uuid.NewString(),
		Email: "fb-" + uuid.NewString() + "@example.com", EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}

	// Without the column, VerifySession and RotateSession delete oldHash at once.
	old1 := "fb-old1-" + uuid.NewString()
	new1 := "fb-new1-" + uuid.NewString()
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
	if err := st.RotateSession(ctx, old1, "fb-x1-"+uuid.NewString(), acc.ActiveEnterpriseID, nowTime); !errors.Is(err, authstore.ErrSessionInvalid) {
		t.Fatalf("RotateSession(old1 reuse without column) err = %v, want ErrSessionInvalid", err)
	}

	// Add the column live.
	addOp, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
		Database:   dbPath,
		Statements: []string{addRotatedAt},
	})
	if err != nil {
		t.Fatalf("add RotatedAt DDL: %v", err)
	}
	if err := addOp.Wait(ctx); err != nil {
		t.Fatalf("add RotatedAt DDL wait: %v", err)
	}

	// At +4m, absence is still cached, so rotation still deletes oldHash immediately.
	advance(4 * time.Minute)
	old2 := "fb-old2-" + uuid.NewString()
	new2 := "fb-new2-" + uuid.NewString()
	if err := st.CreateSession(ctx, old2, acc.UserID, acc.ActiveEnterpriseID, nowTime.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession(old2): %v", err)
	}
	if err := st.RotateSession(ctx, old2, new2, acc.ActiveEnterpriseID, nowTime); err != nil {
		t.Fatalf("RotateSession(old2 at +4m): %v", err)
	}
	if _, err := st.VerifySession(ctx, old2, nowTime); !errors.Is(err, authstore.ErrSessionInvalid) {
		t.Fatalf("VerifySession(old2 at +4m while cached missing) err = %v, want ErrSessionInvalid", err)
	}

	// Past +5m, the store re-checks INFORMATION_SCHEMA and enables grace without restart.
	advance(2 * time.Minute)
	old3 := "fb-old3-" + uuid.NewString()
	new3 := "fb-new3-" + uuid.NewString()
	if err := st.CreateSession(ctx, old3, acc.UserID, acc.ActiveEnterpriseID, nowTime.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession(old3): %v", err)
	}
	if err := st.RotateSession(ctx, old3, new3, acc.ActiveEnterpriseID, nowTime); err != nil {
		t.Fatalf("RotateSession(old3 at +6m): %v", err)
	}
	if _, err := st.VerifySession(ctx, old3, nowTime.Add(5*time.Second)); err != nil {
		t.Fatalf("VerifySession(old3 inside grace after live migration): %v", err)
	}
	if err := st.RotateSession(ctx, old3, "fb-new3b-"+uuid.NewString(), acc.ActiveEnterpriseID, nowTime.Add(5*time.Second)); err != nil {
		t.Fatalf("RotateSession(old3 inside grace after live migration): %v", err)
	}
}
