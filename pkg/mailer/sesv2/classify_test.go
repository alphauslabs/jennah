package sesv2

import (
	"testing"

	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
)

// fix-approval-delivery-error-text: A PERMANENT FAILURE SAYS WHOSE IT IS.
//
// The approval's delivery reason tells the reader either to check the address or
// to contact support, so the classifier must separate a message SES refused for
// its destination from a refusal of the platform's own sending setup.
func TestClassifyRecipientVersusPlatform(t *testing.T) {
	msg := aws.String("detail")
	cases := []struct {
		name      string
		err       error
		transient bool
		recipient bool
	}{
		{"message rejected", &types.MessageRejected{Message: msg}, false, true},
		{"bad request", &types.BadRequestException{Message: msg}, false, true},
		{"not found", &types.NotFoundException{Message: msg}, false, false},
		{"mail-from not verified", &types.MailFromDomainNotVerifiedException{Message: msg}, false, false},
		{"account suspended", &types.AccountSuspendedException{Message: msg}, false, false},
		{"throttled", &types.TooManyRequestsException{Message: msg}, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := classify(c.err)
			if got := mailer.Transient(err); got != c.transient {
				t.Errorf("Transient = %t, want %t", got, c.transient)
			}
			if got := mailer.Recipient(err); got != c.recipient {
				t.Errorf("Recipient = %t, want %t", got, c.recipient)
			}
		})
	}
}
