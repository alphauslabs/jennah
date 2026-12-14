package fleet

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/golang/glog"
)

// Bundle grant expiry alerts (add-ripple-bundle-grant). A grant from an outside
// contract has an end date, and when it passes the bundled access ends but the
// enterprise's tier does not change: removing the datastore on a date would
// break a running guard for a customer who may be renewing. Operators are told
// ahead of time instead, at 30 days, at 7 days, and when it lapses, and decide
// the tier themselves.

const (
	grantAlertHorizon = 30 * 24 * time.Hour
	grantAlert7Days   = 7 * 24 * time.Hour
	// grantLapseGrace bounds how long after its end a lapse is still reported, so
	// switching the alerts on doesn't announce every grant that ever ended.
	grantLapseGrace = 30 * 24 * time.Hour
)

type grantAlertStore interface {
	BundleGrantsEndingBy(ctx context.Context, horizon time.Time) ([]authstore.BundleGrant, error)
	MarkBundleGrantAlerted(ctx context.Context, enterpriseID, grantID, step string) error
}

// grantAlertStep is the alert due for g at now, or "" when none is.
func grantAlertStep(g authstore.BundleGrant, now time.Time) string {
	if !g.RevokedAt.IsZero() {
		return ""
	}
	left := g.EndsAt.Sub(now)
	switch {
	case left <= 0:
		if -left > grantLapseGrace {
			return ""
		}
		return authstore.GrantAlertLapsed
	case left <= grantAlert7Days:
		return authstore.GrantAlert7Days
	case left <= grantAlertHorizon:
		return authstore.GrantAlert30Days
	}
	return ""
}

// SendGrantAlerts sends each grant's due alert once, to the operator address.
// Only the step due now is sent: a grant made with five days left gets the
// 7-day alert, not a late 30-day one. A step is recorded only after its mail is
// accepted, so a failed send is retried on the next run. With no recipient
// configured it logs what it would send and records nothing.
func SendGrantAlerts(ctx context.Context, st grantAlertStore, sender mailer.Sender, to string, now time.Time) (int, error) {
	gs, err := st.BundleGrantsEndingBy(ctx, now.Add(grantAlertHorizon))
	if err != nil {
		return 0, fmt.Errorf("list grants ending: %w", err)
	}
	sent := 0
	for _, g := range gs {
		step := grantAlertStep(g, now)
		if step == "" || slices.Contains(g.AlertedSteps, step) {
			continue
		}
		msg := grantAlertMessage(g, step, to)
		if to == "" || sender == nil {
			glog.Infof("grant alerts: no billing.operatorAlertEmail; would send %q", msg.Subject)
			continue
		}
		if err := sender.Send(ctx, msg); err != nil {
			glog.Errorf("grant alerts: send %q: %v", msg.Subject, err)
			continue
		}
		if err := st.MarkBundleGrantAlerted(ctx, g.EnterpriseID, g.GrantID, step); err != nil {
			glog.Errorf("grant alerts: record %s for %s: %v", step, g.GrantID, err)
			continue
		}
		sent++
	}
	return sent, nil
}

func grantAlertMessage(g authstore.BundleGrant, step, to string) mailer.Message {
	through := g.EndsAt.Add(-time.Nanosecond).UTC().Format("2006-01-02")
	what := fmt.Sprintf("The %s grant from %s for enterprise %s (contract %s, grant %s)", g.Grant, g.Source, g.EnterpriseID, g.ContractRef, g.GrantID)
	var subject, body string
	switch step {
	case authstore.GrantAlertLapsed:
		subject = fmt.Sprintf("jennah: %s grant for %s has ended", g.Source, g.EnterpriseID)
		body = what + fmt.Sprintf(" covered through %s and has ended. The bundled access has stopped.", through)
		if g.TierSet != "" {
			body += fmt.Sprintf("\n\nThe enterprise's tier was not changed: it stays %s until an operator changes it. "+
				"If the contract is not being renewed, lower it with:\n\n  jennah tier-set --config <config> --id %s --tier <tier>\n\n"+
				"If it is being renewed, record the new term with jennah grant-set.", g.TierSet, g.EnterpriseID)
		} else {
			body += "\n\nIf the contract is being renewed, record the new term with jennah grant-set."
		}
	default:
		days := "30 days"
		if step == authstore.GrantAlert7Days {
			days = "7 days"
		}
		subject = fmt.Sprintf("jennah: %s grant for %s ends within %s", g.Source, g.EnterpriseID, days)
		body = what + fmt.Sprintf(" covers through %s, which is within %s. If the contract is renewed, record the new term "+
			"with jennah grant-set before then. When it ends, the bundled access stops and the tier stays as it is.", through, days)
	}
	return mailer.Message{To: to, Subject: subject, Text: strings.TrimSpace(body) + "\n"}
}
