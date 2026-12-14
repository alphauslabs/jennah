package subcmds

import (
	"os"
	"strings"

	"github.com/alphauslabs/jennah-sdk-go/credentials"
	"github.com/alphauslabs/jennah/jnh/params"
)

// Credentials is the CLI's stored session: the session shared with the SDK, plus
// the one marker that is the CLI's alone.
//
// The format, its location, and how it is read and written live in the SDK's
// credentials package, so both clients agree on the bytes by construction rather
// than by two implementations being kept in step. OS-keychain storage is still a
// planned enhancement; the file store is the portable default and works in the
// headless environments the device-code flow targets.
type Credentials struct {
	credentials.Session

	// viaAPIKey marks a session synthesized from an API key rather than loaded
	// from the credentials file. It is unexported so it is never persisted, and
	// it tells the refresh-on-401 helpers to fail fast: an API key has no refresh
	// token, so a 401 means the key itself was rejected, not an expired session.
	//
	// It stays here rather than moving to the shared package because it is a
	// property of how this process was invoked, not of the stored session: there
	// is nothing on disk it could describe.
	viaAPIKey bool
}

// resolveCredentials returns the session to authenticate with. An API key
// (--api-key, or $JENNAH_API_KEY as its default) takes precedence over the
// stored login: it needs no credentials file and is sent as the bearer verbatim
// (authmw branches on the jennah_sk_ prefix), targeting the --endpoint origin.
// With no API key it falls back to the stored session written by `jnh login`.
//
// The ordering is the same one the SDK applies, but it is expressed here rather
// than delegated: the CLI's credential and endpoint arrive through cobra flags,
// which a resolver in a library cannot see. What is shared is the file itself.
func resolveCredentials() (*Credentials, error) {
	if key := APIKey(); key != "" {
		return &Credentials{
			Session: credentials.Session{
				Endpoint:    params.Endpoint,
				AccessToken: key,
				TokenType:   "Bearer",
			},
			viaAPIKey: true,
		}, nil
	}
	return loadCredentials()
}

// APIKey returns the API key this invocation authenticates with: the --api-key
// flag when it was passed, otherwise $JENNAH_API_KEY.
//
// The environment is read HERE rather than being installed as the flag's default
// value, because cobra renders a flag's default into its help text: binding the
// variable as the default put the live secret into `jnh --help` and into every
// subcommand's help, which is output people paste into bug reports and agents
// capture into transcripts. Precedence is unchanged, the flag still wins.
func APIKey() string {
	if key := strings.TrimSpace(params.APIKey); key != "" {
		return key
	}
	return strings.TrimSpace(os.Getenv(apiKeyEnv))
}

// apiKeyEnv names the environment variable holding an API key.
const apiKeyEnv = "JENNAH_API_KEY"

// credentialsPath returns the stored session's location, which the shared
// package derives from the per-user config directory (~/.config on Linux,
// honoring XDG_CONFIG_HOME).
func credentialsPath() (string, error) {
	return credentials.Path()
}

func loadCredentials() (*Credentials, error) {
	s, err := credentials.Load()
	if err != nil {
		return nil, err
	}
	return &Credentials{Session: *s}, nil
}

// saveCredentials writes creds atomically with 0600 perms, creating the parent
// directory 0700 if needed. The API-key marker is not part of the session and is
// therefore not written.
func saveCredentials(c *Credentials) error {
	return credentials.Save(&c.Session)
}

// deleteCredentials removes the stored session; a missing file is not an error.
func deleteCredentials() error {
	return credentials.Delete()
}
