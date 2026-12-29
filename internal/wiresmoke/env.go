package wiresmoke

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Config is everything the operator chose for a run.
type Config struct {
	// Endpoint is the gateway origin (http/https URL).
	Endpoint string

	// GatewayEndpoint optionally overrides the gRPC ext_authz and OTLP endpoint
	// (for example, https://jennah-gw.alphaus.cloud or 127.0.0.1:8085). When
	// empty, gateway gRPC cases use GetGatewayStatus.controlPlaneEndpoint or skip.
	GatewayEndpoint string

	// Token is the Bearer credential every case starts from: a JWT access token or
	// a jennah_sk_ API key for an entitled enterprise.
	Token string

	// Region is the Jennah region the run's fixtures are homed in; empty means the
	// server's own default, which is not knowable until a resource comes back.
	Region string

	// RegionB is a second region for the cross-region cases; empty means auto-pick
	// from the platform's own /v1/locations, or skip if there is only one.
	RegionB string

	// Dim is a bring-your-own-vector width; 0 means managed embedding
	// (ML.PREDICT), which needs an embedding endpoint configured for the region.
	Dim int

	// Keep suppresses cleanup of the data a run created, for inspection after a
	// failure. It never suppresses revoking a credential.
	Keep bool

	// Formation opts into the cases that spend real model tokens (`memory:form`).
	//
	// An opt-in rather than a default because every other case in this suite is
	// free to run, and a post-deploy check that quietly bills per invocation is one
	// an operator learns to skip. The half of the formation surface that costs
	// nothing (its refusals, and therefore whether the route is served at all) runs
	// without it.
	Formation bool
}

// Env is what a case is handed: the run's credential, its configuration, the
// per-run name prefix, and the cleanup stacks. Fixtures shared by the cases of
// one category are memoized on it through Once.
type Env struct {
	// Client authenticates as the run's own credential.
	Client *Client

	// Cfg is the operator's choices for this run.
	Cfg Config

	// RunID identifies this run. Every resource a case creates is named under it,
	// so two runs against the same live enterprise (or a run against a database
	// still holding a previous run's leftovers) neither collide nor depend on each
	// other.
	RunID string

	// caseCleanups is reset by the runner around each case and drained when the
	// case ends, whether it passed or failed.
	caseCleanups []cleanup

	// runCleanups outlives the case that pushed it, for the fixtures several cases
	// in a category share. Drained after the last case.
	runCleanups []cleanup

	// once memoizes the shared fixtures, errors included: a fixture that could not
	// be built is not retried per case, and every case depending on it fails for
	// the one reason it actually failed.
	once map[string]*onceSlot
}

type cleanup struct {
	desc string
	// always runs even under --keep. Reserved for credentials: leaving a smoke
	// run's data behind is a choice an operator can make, and leaving a live
	// credential behind is not.
	always bool
	fn     func(context.Context) error
}

type onceSlot struct {
	val  any
	err  error
	done bool
}

// NewEnv builds the environment for a run.
func NewEnv(cfg Config) *Env {
	return &Env{
		Client: NewClient(cfg.Endpoint, cfg.Token),
		Cfg:    cfg,
		RunID:  newRunID(),
		once:   map[string]*onceSlot{},
	}
}

// newRunID is the `wsm-<short>` prefix every resource a run creates is named
// under. Short enough to read in an id, wide enough that two runs minutes apart
// do not collide.
func newRunID() string {
	return "wsm-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
}

// Name is a per-run name for something a case creates: `wsm-<short>-<suffix>`.
func (e *Env) Name(suffix string) string { return e.RunID + "-" + suffix }

// Defer registers cleanup that runs when the current case ends, pass or fail.
// Under --keep it is skipped and named instead.
func (e *Env) Defer(desc string, fn func(context.Context) error) {
	e.caseCleanups = append(e.caseCleanups, cleanup{desc: desc, fn: fn})
}

// DeferRun registers cleanup that runs after the last case of the run, for a
// fixture more than one case shares. Under --keep it is skipped and named.
func (e *Env) DeferRun(desc string, fn func(context.Context) error) {
	e.runCleanups = append(e.runCleanups, cleanup{desc: desc, fn: fn})
}

// DeferAlways registers cleanup that runs when the current case ends and is NOT
// suppressed by --keep.
func (e *Env) DeferAlways(desc string, fn func(context.Context) error) {
	e.caseCleanups = append(e.caseCleanups, cleanup{desc: desc, always: true, fn: fn})
}

// Once memoizes a fixture under key, error included, so the cases of a category
// can share what one of them built. Cleanup registered by build must use DeferRun:
// the fixture outlives the case that happened to be first.
func (e *Env) Once(ctx context.Context, key string, build func(context.Context) (any, error)) (any, error) {
	slot, found := e.once[key]
	if !found {
		slot = &onceSlot{}
		e.once[key] = slot
	}
	if !slot.done {
		slot.val, slot.err = build(ctx)
		slot.done = true
	}
	return slot.val, slot.err
}

// ErrAlreadyGone is what a cleanup returns when a case already removed what it
// was registered to remove. It is neither a failure nor a removal, and the run
// reports it as neither: a cleanup that returned nil there would print "removed"
// for something it did not touch, which is the one thing the cleanup lines are
// read for.
var ErrAlreadyGone = errors.New("already removed by a case")

// MintedKey is a narrow credential a case minted for itself, with a client
// authenticating as it.
type MintedKey struct {
	// Client acts as the minted key: same endpoint, same transport, narrow
	// credential.
	Client *Client

	// Key is what the mint reported back, so a case can assert the reach it
	// actually got before drawing a conclusion from what that reach cannot do.
	Key *authpb.ApiKey

	// Secret is the raw credential, for a case that needs to present it itself.
	Secret string
}

// MintKey creates an API key from req and returns a client authenticating as it.
// Revoking it is registered as case cleanup that runs even under --keep: a
// short-lived key with reach over one throwaway scope is a small thing, and
// leaving one behind on a smoke run is still a credential nobody asked for.
//
// req's label is prefixed with the run id, and an unset expiry becomes 15
// minutes, so a run that dies before its cleanup leaves nothing durable.
func (e *Env) MintKey(ctx context.Context, req *authpb.CreateApiKeyRequest) (*MintedKey, error) {
	if e.Client.IsAPIKey() {
		// A precondition should have caught this. Failing here rather than
		// returning something unusable keeps the mistake loud.
		return nil, fmt.Errorf("this run is authenticated with an API key, and a key cannot mint one")
	}
	req.Label = e.RunID + " " + req.GetLabel()
	if req.GetExpiresAt() == nil {
		req.ExpiresAt = timestamppb.New(time.Now().Add(15 * time.Minute))
	}

	var minted authpb.CreateApiKeyResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, ApiKeysPath, req, &minted); err != nil {
		return nil, Fail("CreateApiKey("+req.GetLabel()+")", err)
	}
	keyID, secret := minted.GetKey().GetKeyId(), minted.GetSecret()
	if secret == "" {
		return nil, fmt.Errorf("FAIL: the mint returned no secret, so the case cannot authenticate as the key")
	}
	e.DeferAlways("api key "+keyID, func(ctx context.Context) error {
		var r authpb.RevokeApiKeyResponse
		if _, err := e.Client.Do(ctx, http.MethodPost, ApiKeyRevokePath(keyID), &authpb.RevokeApiKeyRequest{KeyId: keyID}, &r); err != nil {
			// The leftover line names it, and a live credential is the one leftover
			// that is not merely untidy.
			return fmt.Errorf("STILL ACTIVE: %w", err)
		}
		return nil
	})
	return &MintedKey{
		Client: e.Client.WithToken(secret),
		Key:    minted.GetKey(),
		Secret: secret,
	}, nil
}

// PickSecondRegion resolves a second region for the cross-region cases: the
// explicit --region-b when it was given, otherwise one auto-picked from
// /v1/locations, the platform's own discovery surface, so the pick follows what
// the fleet actually serves rather than a flag kept in sync by hand. It returns
// "" when the fleet advertises no second region that could host a memory scope.
//
// exclude is the region the run's own fixtures resolved to, which is not the same
// as the --region flag: those differ whenever --region is empty, which is the
// common invocation. The server's default is not knowable until a resource comes
// back, and picking before then reliably chose the default itself.
func (e *Env) PickSecondRegion(ctx context.Context, exclude string) (string, error) {
	if e.Cfg.RegionB != "" {
		return e.Cfg.RegionB, nil
	}
	var locs platformpb.ListLocationsResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, LocationsPath, nil, &locs); err != nil {
		return "", Fail("ListLocations", err)
	}
	for _, l := range locs.GetLocations() {
		// Only a location that serves AGENTS can host a memory scope, and it has to
		// differ from the run's own region to be a second one.
		if l.GetAgents() == nil || l.GetId() == "" || l.GetId() == exclude {
			continue
		}
		return l.GetId(), nil
	}
	return "", nil
}

// SemanticMode names how the run embeds, for the run header.
func (c Config) SemanticMode() string {
	if c.Dim > 0 {
		return fmt.Sprintf("bring-your-own-vector width=%d", c.Dim)
	}
	return "managed embedding (ML.PREDICT)"
}
