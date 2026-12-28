package subcmds

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

type stubReconcileGatewayStore struct {
	gatewaystore.Backend
	gotOpts gatewaystore.ReconcileUsageOptions
	res     gatewaystore.ReconcileUsageResult
}

func (s *stubReconcileGatewayStore) ReconcileUsageDays(_ context.Context, opts gatewaystore.ReconcileUsageOptions) (gatewaystore.ReconcileUsageResult, error) {
	s.gotOpts = opts
	return s.res, nil
}

func TestParseReconcileUsageRange(t *testing.T) {
	now := time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC)

	since, until, err := parseReconcileUsageRange("", "", now)
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	wantUntil := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	wantSince := wantUntil.AddDate(0, 0, -gatewaystore.DefaultEventRetentionDays)
	if !since.Equal(wantSince) || !until.Equal(wantUntil) {
		t.Fatalf("defaults = (%v, %v), want (%v, %v)", since, until, wantSince, wantUntil)
	}

	since, until, err = parseReconcileUsageRange("2026-12-01", "2026-12-10", now)
	if err != nil {
		t.Fatalf("explicit: %v", err)
	}
	if since.Format("2006-01-02") != "2026-12-01" || until.Format("2006-01-02") != "2026-12-10" {
		t.Fatalf("explicit = (%v, %v)", since, until)
	}

	if _, _, err := parseReconcileUsageRange("2026-12-20", "2026-12-10", now); err == nil {
		t.Fatal("expected error when since > until")
	}
	if _, _, err := parseReconcileUsageRange("bad-date", "2026-12-10", now); err == nil {
		t.Fatal("expected error for invalid --since")
	}
	if _, _, err := parseReconcileUsageRange("2026-12-01", "2026/12/10", now); err == nil {
		t.Fatal("expected error for invalid --until")
	}
}

func TestRunReconcileUsageOutput(t *testing.T) {
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	stub := &stubReconcileGatewayStore{
		res: gatewaystore.ReconcileUsageResult{
			SinceDay:          day,
			UntilDay:          day,
			DryRun:            true,
			Enterprises:       1,
			DaysChecked:       1,
			DaysChanged:       1,
			RowsDeleted:       1,
			RowsUpserted:      2,
			ActorRowsDeleted:  1,
			ActorRowsUpserted: 3,
			Diffs: []gatewaystore.ReconcileUsageDayDiff{{
				EnterpriseID:       "ent-1",
				Day:                day,
				RowsDeleted:        1,
				RowsUpserted:       2,
				ActorRowsDeleted:   1,
				ActorRowsUpserted:  3,
				DeltaTotalRequests: 3,
				DeltaUSDMicros:     1500,
			}},
		},
	}

	var buf bytes.Buffer
	err := runReconcileUsage(context.Background(), stub, gatewaystore.ReconcileUsageOptions{
		EnterpriseID: "ent-1",
		SinceDay:     day,
		UntilDay:     day,
		DryRun:       true,
	}, &buf)
	if err != nil {
		t.Fatalf("runReconcileUsage: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"expired past eventRetentionDays",
		"auditStoragePaused",
		"[DRY RUN]",
		"days_changed=1",
		"actor_rows_deleted=1",
		"actor_rows_upserted=3",
		"ent-1 2026-12-10",
		"actor_deleted=1",
		"actor_upserted=3",
		"d_total=+3",
		"d_usd_micros=+1500",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestGatewayCmdWiring(t *testing.T) {
	cmd := GatewayCmd()
	if cmd.Name() != "gateway" {
		t.Fatalf("cmd.Name() = %q, want gateway", cmd.Name())
	}
	found := false
	for _, sub := range cmd.Commands() {
		if sub.Name() == "reconcile-usage" {
			found = true
			for _, flagName := range []string{"enterprise", "since", "until", "dry-run"} {
				if sub.Flags().Lookup(flagName) == nil {
					t.Errorf("reconcile-usage missing flag --%s", flagName)
				}
			}
		}
	}
	if !found {
		t.Fatal("gateway command missing reconcile-usage subcommand")
	}
}
