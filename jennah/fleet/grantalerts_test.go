package fleet

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/mailer"
)

type fakeGrantStore struct{ grants []authstore.BundleGrant }

func (f *fakeGrantStore) BundleGrantsEndingBy(_ context.Context, horizon time.Time) ([]authstore.BundleGrant, error) {
	var out []authstore.BundleGrant
	for _, g := range f.grants {
		if g.RevokedAt.IsZero() && !g.EndsAt.After(horizon) {
			out = append(out, g)
		}
	}
	return out, nil
}

func (f *fakeGrantStore) MarkBundleGrantAlerted(_ context.Context, _, id, step string) error {
	for i := range f.grants {
		if f.grants[i].GrantID == id && !slices.Contains(f.grants[i].AlertedSteps, step) {
			f.grants[i].AlertedSteps = append(f.grants[i].AlertedSteps, step)
		}
	}
	return nil
}

func grantEnding(id string, ends time.Time) authstore.BundleGrant {
	return authstore.BundleGrant{
		EnterpriseID: "ent_" + id, GrantID: id, Grant: authstore.GrantManagedAgents, Source: authstore.GrantSourceRipple,
		ContractRef: "CRM-" + id, StartsAt: ends.AddDate(-1, 0, 0), EndsAt: ends, TierSet: "team",
	}
}

func TestEachGrantAlertStepIsSentOnce(t *testing.T) {
	now := time.Date(2027, 11, 1, 0, 0, 0, 0, time.UTC)
	st := &fakeGrantStore{grants: []authstore.BundleGrant{grantEnding("a", now.AddDate(0, 0, 20))}}
	mail := mailer.NewCapture()
	run := func(at time.Time) {
		if _, err := SendGrantAlerts(context.Background(), st, mail, "ops@example.test", at); err != nil {
			t.Fatal(err)
		}
	}
	run(now)
	run(now.Add(time.Hour))
	if mail.Count() != 1 || !strings.Contains(mail.Sent()[0].Subject, "within 30 days") {
		t.Fatalf("30-day step: %+v", mail.Sent())
	}
	run(now.AddDate(0, 0, 14))
	run(now.AddDate(0, 0, 15))
	if mail.Count() != 2 || !strings.Contains(mail.Sent()[1].Subject, "within 7 days") {
		t.Fatalf("7-day step: %+v", mail.Sent())
	}
	run(now.AddDate(0, 0, 20).Add(time.Hour))
	run(now.AddDate(0, 0, 21))
	if mail.Count() != 3 {
		t.Fatalf("lapse step: %+v", mail.Sent())
	}
	lapse := mail.Sent()[2]
	for _, want := range []string{"has ended", "stays team", "jennah tier-set", "--id ent_a", "covered through 2027-11-20"} {
		if !strings.Contains(lapse.Subject+lapse.Text, want) {
			t.Fatalf("lapse mail lacks %q:\n%s\n%s", want, lapse.Subject, lapse.Text)
		}
	}
}

func TestGrantAlertOnlyTheStepDueNow(t *testing.T) {
	now := time.Date(2027, 11, 1, 0, 0, 0, 0, time.UTC)
	st := &fakeGrantStore{grants: []authstore.BundleGrant{grantEnding("b", now.AddDate(0, 0, 5))}}
	mail := mailer.NewCapture()
	if _, err := SendGrantAlerts(context.Background(), st, mail, "ops@example.test", now); err != nil {
		t.Fatal(err)
	}
	if mail.Count() != 1 || !strings.Contains(mail.Sent()[0].Subject, "7 days") {
		t.Fatalf("want only the 7-day alert: %+v", mail.Sent())
	}
}

func TestRevokedAndLongEndedGrantsGetNoAlert(t *testing.T) {
	now := time.Date(2027, 11, 1, 0, 0, 0, 0, time.UTC)
	revoked := grantEnding("c", now.AddDate(0, 0, 5))
	revoked.RevokedAt = now.AddDate(0, 0, -1)
	st := &fakeGrantStore{grants: []authstore.BundleGrant{revoked, grantEnding("d", now.AddDate(0, -3, 0))}}
	mail := mailer.NewCapture()
	if _, err := SendGrantAlerts(context.Background(), st, mail, "ops@example.test", now); err != nil {
		t.Fatal(err)
	}
	if mail.Count() != 0 {
		t.Fatalf("alerts sent: %+v", mail.Sent())
	}
}

func TestGrantAlertRetriedAfterAFailedSendAndLoggedWithoutARecipient(t *testing.T) {
	now := time.Date(2027, 11, 1, 0, 0, 0, 0, time.UTC)
	st := &fakeGrantStore{grants: []authstore.BundleGrant{grantEnding("e", now.AddDate(0, 0, 3))}}
	mail := mailer.NewCapture()
	if _, err := SendGrantAlerts(context.Background(), st, mail, "", now); err != nil {
		t.Fatal(err)
	}
	if mail.Count() != 0 || len(st.grants[0].AlertedSteps) != 0 {
		t.Fatal("sent or recorded without a recipient")
	}
	mail.FailWith(func(mailer.Message) error { return errors.New("smtp down") })
	_, _ = SendGrantAlerts(context.Background(), st, mail, "ops@example.test", now)
	if len(st.grants[0].AlertedSteps) != 0 {
		t.Fatal("a failed send was recorded")
	}
	mail.FailWith(nil)
	_, _ = SendGrantAlerts(context.Background(), st, mail, "ops@example.test", now.Add(time.Hour))
	if len(st.grants[0].AlertedSteps) != 1 {
		t.Fatalf("not retried: %+v", st.grants[0])
	}
}
