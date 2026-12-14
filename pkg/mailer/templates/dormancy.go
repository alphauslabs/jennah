package templates

import (
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/mailer"
)

// DormancyNotice is the notice a root or admin member of an inactive Free
// enterprise receives before it is deleted (add-free-tier, capability
// free-tier-dormancy). It carries no tenant-supplied content, so it needs no
// scrubber.
type DormancyNotice struct {
	To string
	// DeleteAfter is the earliest instant the enterprise can be deleted.
	DeleteAfter time.Time
	// LeadDays is the notice's lead, for the subject line.
	LeadDays int
	// ConsoleURL is where the recipient signs in to keep the account; optional.
	ConsoleURL string
}

// Render builds the message. It states the deletion date, that the enterprise's
// memory is deleted with it, and that any use of the account before then cancels
// the deletion.
func (d DormancyNotice) Render() (mailer.Message, error) {
	date := d.DeleteAfter.UTC().Format("2 January 2006")
	signIn := "Signing in, or any use of the account's API keys, cancels the deletion."
	if d.ConsoleURL != "" {
		signIn = fmt.Sprintf("Signing in at %s, or any use of the account's API keys, cancels the deletion.", d.ConsoleURL)
	}
	text := fmt.Sprintf(`Your Jennah free account has been inactive, and it is scheduled for permanent deletion on or after %s (UTC).

Deletion removes the account and everything it holds: every agent workspace and its memory, every subject scope, and the account's settings, keys and members' access. It cannot be undone.

%s Nothing else is needed to keep the account.

You are receiving this because you are an owner or administrator of the account.
`, date, signIn)
	m := mailer.Message{
		To:      d.To,
		Subject: fmt.Sprintf("Your inactive Jennah free account will be deleted in %d days", d.LeadDays),
		Text:    text,
	}
	return m, m.Validate()
}
