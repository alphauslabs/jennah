package subcmds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

type doctorCheck struct {
	Name      string `json:"name"`
	Status    string `json:"status"` // "ok", "fail", or "skip"
	LatencyMs int64  `json:"latencyMs"`
	Detail    string `json:"detail"`
	Hint      string `json:"hint,omitempty"`
}

type doctorCapabilities struct {
	StorageDriver      string `json:"storageDriver"`
	LexicalSearch      bool   `json:"lexicalSearch"`
	VectorSearch       bool   `json:"vectorSearch"`
	PhysicalTimeTravel bool   `json:"physicalTimeTravel"`
	MultiRegionRouting bool   `json:"multiRegionRouting"`
	NativeRowTTL       bool   `json:"nativeRowTtl"`
}

type doctorReport struct {
	Endpoint     string              `json:"endpoint"`
	OK           bool                `json:"ok"`
	Capabilities *doctorCapabilities `json:"capabilities,omitempty"`
	Checks       []doctorCheck       `json:"checks"`
}

// DoctorCmd verifies that a Jennah endpoint (and optionally agentgateway and
// caller credentials) is reachable and wired cleanly. Designed for both human
// operators and coding agents self-verifying a local or VPC stack.
func DoctorCmd() *cobra.Command {
	var (
		gatewayURL  string
		requireAuth bool
	)
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Verify Jennah endpoint health, capabilities, locations, and credentials",
		Long: `Run a deterministic health and wiring check against the target Jennah
endpoint (jennah-proxy -> jennah gRPC -> database).

Checks proxy liveness (/healthz), storage capabilities (/v1/capabilities),
placement locations (/v1/locations), optional caller authentication
(/v1/whoami when --api-key, $JENNAH_API_KEY, or a stored login exists), and
optional agentgateway reachability (--gateway or $JENNAH_GATEWAY_URL).

Exits 0 when all active checks pass, and non-zero if any check fails.`,
		Example: `  # Verify a local Docker Compose stack
  jnh doctor --endpoint http://127.0.0.1:8090 --gateway http://127.0.0.1:3000

  # Machine-readable report for coding agents and scripts
  jnh doctor --endpoint http://127.0.0.1:8090 -o json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			endpoint := resolveDoctorEndpoint(cmd)
			gw := strings.TrimSpace(gatewayURL)
			if gw == "" {
				gw = strings.TrimSpace(os.Getenv("JENNAH_GATEWAY_URL"))
			}

			report := runDoctor(ctx, endpoint, gw, requireAuth)
			if err := printDoctorReport(report); err != nil {
				return err
			}
			if !report.OK {
				return fmt.Errorf("one or more doctor checks failed")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&gatewayURL, "gateway", "", "optional agentgateway URL to verify (default $JENNAH_GATEWAY_URL)")
	cmd.Flags().BoolVar(&requireAuth, "require-auth", false, "fail instead of skipping when no API key or stored login is configured")
	return cmd
}

func resolveDoctorEndpoint(cmd *cobra.Command) string {
	endpoint := strings.TrimRight(strings.TrimSpace(params.Endpoint), "/")
	if !cmd.Flags().Changed("endpoint") && strings.TrimSpace(os.Getenv("JENNAH_ENDPOINT")) == "" && APIKey() == "" {
		if creds, err := loadCredentials(); err == nil && strings.TrimSpace(creds.Endpoint) != "" {
			endpoint = strings.TrimRight(strings.TrimSpace(creds.Endpoint), "/")
		}
	}
	return endpoint
}

func runDoctor(ctx context.Context, endpoint, gatewayURL string, requireAuth bool) doctorReport {
	cl := newClient(endpoint)
	report := doctorReport{
		Endpoint: endpoint,
		OK:       true,
	}

	// 1. Proxy liveness (/healthz).
	start := time.Now()
	if err := cl.healthz(ctx); err != nil {
		report.OK = false
		report.Checks = append(report.Checks, doctorCheck{
			Name:      "proxy_health",
			Status:    "fail",
			LatencyMs: time.Since(start).Milliseconds(),
			Detail:    err.Error(),
			Hint:      "Ensure jennah-proxy is running and --endpoint (or $JENNAH_ENDPOINT) points to it.",
		})
	} else {
		report.Checks = append(report.Checks, doctorCheck{
			Name:      "proxy_health",
			Status:    "ok",
			LatencyMs: time.Since(start).Milliseconds(),
			Detail:    "reachable (/healthz 200)",
		})
	}

	// 2. Backend gRPC + storage capabilities (/v1/capabilities).
	start = time.Now()
	var caps platformpb.GetCapabilitiesResponse
	if err := cl.getCapabilities(ctx, &caps); err != nil {
		report.OK = false
		report.Checks = append(report.Checks, doctorCheck{
			Name:      "capabilities",
			Status:    "fail",
			LatencyMs: time.Since(start).Milliseconds(),
			Detail:    err.Error(),
			Hint:      "Verify jennah gRPC server is running and jennah-proxy -grpc-endpoint points to it.",
		})
	} else {
		report.Capabilities = &doctorCapabilities{
			StorageDriver:      caps.GetStorageDriver(),
			LexicalSearch:      caps.GetLexicalSearch(),
			VectorSearch:       caps.GetVectorSearch(),
			PhysicalTimeTravel: caps.GetPhysicalTimeTravel(),
			MultiRegionRouting: caps.GetMultiRegionRouting(),
			NativeRowTTL:       caps.GetNativeRowTtl(),
		}
		var features []string
		if caps.GetVectorSearch() {
			features = append(features, "vector")
		}
		if caps.GetLexicalSearch() {
			features = append(features, "lexical")
		}
		if caps.GetPhysicalTimeTravel() {
			features = append(features, "time-travel")
		}
		detail := fmt.Sprintf("driver=%s", caps.GetStorageDriver())
		if len(features) > 0 {
			detail += " (" + strings.Join(features, ", ") + ")"
		}
		report.Checks = append(report.Checks, doctorCheck{
			Name:      "capabilities",
			Status:    "ok",
			LatencyMs: time.Since(start).Milliseconds(),
			Detail:    detail,
		})
	}

	// 3. Placement topology (/v1/locations).
	start = time.Now()
	var locs platformpb.ListLocationsResponse
	if err := cl.listLocations(ctx, &locs); err != nil {
		report.OK = false
		report.Checks = append(report.Checks, doctorCheck{
			Name:      "locations",
			Status:    "fail",
			LatencyMs: time.Since(start).Milliseconds(),
			Detail:    err.Error(),
			Hint:      "Run `jennah migrate` and verify dataPlane/datastore regions in config.yaml.",
		})
	} else {
		ids := make([]string, 0, len(locs.GetLocations()))
		for _, l := range locs.GetLocations() {
			ids = append(ids, l.GetId())
		}
		report.Checks = append(report.Checks, doctorCheck{
			Name:      "locations",
			Status:    "ok",
			LatencyMs: time.Since(start).Milliseconds(),
			Detail:    fmt.Sprintf("%d location(s): %s", len(ids), strings.Join(ids, ", ")),
		})
	}

	// 4. Optional authentication check (/v1/whoami).
	token, authSource := doctorCredential(endpoint)
	if token == "" {
		status := "skip"
		if requireAuth {
			status = "fail"
			report.OK = false
		}
		report.Checks = append(report.Checks, doctorCheck{
			Name:   "auth",
			Status: status,
			Detail: "no API key or stored login",
			Hint:   "Set JENNAH_API_KEY (or --api-key) or run `jnh login`.",
		})
	} else {
		start = time.Now()
		who, httpStatus, err := cl.whoami(ctx, token)
		if err != nil || httpStatus == http.StatusUnauthorized || who == nil {
			report.OK = false
			detail := "unauthorized (401)"
			if err != nil {
				detail = err.Error()
			}
			report.Checks = append(report.Checks, doctorCheck{
				Name:      "auth",
				Status:    "fail",
				LatencyMs: time.Since(start).Milliseconds(),
				Detail:    fmt.Sprintf("%s failed: %s", authSource, detail),
				Hint:      "Run `jnh login` to refresh your session or verify JENNAH_API_KEY.",
			})
		} else {
			id := who.GetIdentity()
			whoDetail := fmt.Sprintf("authenticated via %s (enterprise=%s", authSource, activeEnterpriseLabel(who))
			if id.GetEmail() != "" {
				whoDetail += ", user=" + id.GetEmail()
			} else if id.GetUserId() != "" {
				whoDetail += ", user=" + id.GetUserId()
			}
			whoDetail += ")"
			report.Checks = append(report.Checks, doctorCheck{
				Name:      "auth",
				Status:    "ok",
				LatencyMs: time.Since(start).Milliseconds(),
				Detail:    whoDetail,
			})
		}
	}

	// 5. Optional agentgateway reachability check.
	if gatewayURL != "" {
		start = time.Now()
		gwURL := strings.TrimRight(gatewayURL, "/")
		if err := probeGateway(ctx, gwURL); err != nil {
			report.OK = false
			report.Checks = append(report.Checks, doctorCheck{
				Name:      "gateway",
				Status:    "fail",
				LatencyMs: time.Since(start).Milliseconds(),
				Detail:    err.Error(),
				Hint:      "Verify agentgateway is running and listening on " + gwURL + ".",
			})
		} else {
			report.Checks = append(report.Checks, doctorCheck{
				Name:      "gateway",
				Status:    "ok",
				LatencyMs: time.Since(start).Milliseconds(),
				Detail:    "reachable (" + gwURL + ")",
			})
		}
	}

	return report
}

func doctorCredential(endpoint string) (token, source string) {
	if key := APIKey(); key != "" {
		return key, "api-key"
	}
	if creds, err := loadCredentials(); err == nil &&
		strings.TrimSpace(creds.AccessToken) != "" &&
		strings.TrimRight(strings.TrimSpace(creds.Endpoint), "/") == endpoint {
		return creds.AccessToken, "stored-login"
	}
	return "", ""
}

// probeGateway verifies that agentgateway accepts HTTP connections on gwURL.
// Any HTTP response (including 401/403/404 from an auth-protected route) proves
// the gateway listener is up and responding; only transport errors fail.
func probeGateway(ctx context.Context, gwURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gwURL+"/", nil)
	if err != nil {
		return err
	}
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func printDoctorReport(report doctorReport) error {
	switch pres.format {
	case FormatJSON:
		var (
			b   []byte
			err error
		)
		if pres.compact {
			b, err = json.Marshal(report)
		} else {
			b, err = json.MarshalIndent(report, "", "  ")
		}
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, string(b))
		return err

	case FormatNDJSON:
		for _, c := range report.Checks {
			b, err := json.Marshal(c)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintln(stdout, string(b)); err != nil {
				return err
			}
		}
		return nil

	case FormatName:
		for _, c := range report.Checks {
			if _, err := fmt.Fprintln(stdout, c.Name); err != nil {
				return err
			}
		}
		return nil

	default:
		fmt.Fprintf(stdout, "Endpoint: %s\n\n", report.Endpoint)
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "CHECK\tSTATUS\tLATENCY\tDETAIL")
		for _, c := range report.Checks {
			lat := "-"
			if c.Status != "skip" {
				lat = fmt.Sprintf("%dms", c.LatencyMs)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", c.Name, strings.ToUpper(c.Status), lat, c.Detail)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		var hints []doctorCheck
		for _, c := range report.Checks {
			if c.Hint != "" && c.Status != "ok" {
				hints = append(hints, c)
			}
		}
		if len(hints) > 0 {
			fmt.Fprintln(stdout)
			for _, h := range hints {
				fmt.Fprintf(stdout, "Hint (%s): %s\n", h.Name, h.Hint)
			}
		}
		return nil
	}
}
