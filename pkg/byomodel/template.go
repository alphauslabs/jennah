package byomodel

import (
	"net/url"
	"strings"
)

// LaunchStackURL is the AWS console link that opens the stack-creation form for
// the published Bedrock role template (deploy/byo/bedrock-role.yaml), with the
// enterprise's external ID and the platform principal already filled in
// (add-byo-formation-model, design D11a). Empty when no template is published.
//
// The external ID travels in the URL, which is safe: it is not a secret. What
// protects the role is that only the platform principal can present it.
//
// No region in the link: the console opens the administrator's own default
// region, and IAM roles are global, so where the stack lives does not matter.
func LaunchStackURL(templateURL, principalARN, externalID string) string {
	if strings.TrimSpace(templateURL) == "" {
		return ""
	}
	q := url.Values{}
	q.Set("templateURL", templateURL)
	q.Set("stackName", "jennah-formation")
	q.Set("param_PrincipalArn", principalARN)
	q.Set("param_ExternalId", externalID)
	// The console reads the quick-create parameters from the fragment.
	return "https://console.aws.amazon.com/cloudformation/home#/stacks/quickcreate?" + q.Encode()
}
