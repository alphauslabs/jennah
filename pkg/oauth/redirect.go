package oauth

import (
	"fmt"
	"net/url"
)

// ValidateAppRedirect guards against open redirects: an empty value defaults to
// the public base URL; otherwise the target must be same-host-and-https as the
// base URL, an https origin in allowedOrigins (e.g. the web console BFF on its
// own subdomain), or a loopback address (for the local test harness). Returns
// the redirect to use.
func ValidateAppRedirect(base string, allowedOrigins []string, redirect string) (string, error) {
	if redirect == "" {
		return base, nil
	}
	u, err := url.Parse(redirect)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("must be an absolute http(s) URL")
	}
	switch u.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return redirect, nil // local test harness
	}
	if bu, err := url.Parse(base); err == nil && u.Scheme == "https" && u.Host == bu.Host {
		return redirect, nil
	}
	// Extra allowed origins (exact scheme://host match), e.g. the BFF subdomain.
	reqOrigin := u.Scheme + "://" + u.Host
	for _, o := range allowedOrigins {
		if o != "" && u.Scheme == "https" && reqOrigin == o {
			return redirect, nil
		}
	}
	return "", fmt.Errorf("host %q is not an allowed redirect target", u.Host)
}
