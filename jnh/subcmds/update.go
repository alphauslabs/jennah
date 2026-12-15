package subcmds

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/minio/selfupdate"
	"github.com/spf13/cobra"
	"golang.org/x/mod/semver"
)

// defaultBaseURL is the public GitHub repository where jnh releases are
// published (see .github/workflows/release-jnh.yml). Custom static mirrors
// remain supported via --base-url or JNH_BASE_URL (using /cli/stable.txt and
// /cli/<ver>/<asset>).
const defaultBaseURL = "https://github.com/alphauslabs/jennah"

// githubAPIBase and updateHTTPClient are package-level seams so unit tests can
// exercise both the GitHub Releases path and custom mirror path offline.
var (
	githubAPIBase    = "https://api.github.com"
	updateHTTPClient = http.DefaultClient
)

// updateCheckInterval throttles the background "new version available" nudge so
// startup hits the network at most once per interval.
const updateCheckInterval = 24 * time.Hour

// DefaultBaseURL resolves the artifact origin from the environment, falling back
// to the public GitHub repository. package main uses it as the default for the
// --base-url flag so the flag and the startup nudge stay consistent.
func DefaultBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("JNH_BASE_URL")); v != "" {
		return v
	}
	return defaultBaseURL
}

// parseGitHubRepo reports whether base points at a GitHub repository root
// (https://github.com/<owner>/<repo>) and returns its owner and repo name.
func parseGitHubRepo(base string) (owner, repo string, ok bool) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil {
		return "", "", false
	}
	if (u.Scheme != "https" && u.Scheme != "http") || !strings.EqualFold(u.Host, "github.com") {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	repo = strings.TrimSuffix(parts[1], ".git")
	if repo == "" {
		return "", "", false
	}
	return parts[0], repo, true
}

// normalizeSemver turns a release tag ("jnh-v1.2.3") into a semver string
// ("v1.2.3") that golang.org/x/mod/semver understands, or "" if it can't.
func normalizeSemver(tag string) string {
	v := strings.TrimSpace(tag)
	v = strings.TrimPrefix(v, "jnh-")
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !semver.IsValid(v) {
		return ""
	}
	return v
}

// isNewer reports whether latest is a strictly newer release than current.
// Non-release builds (current == "dev", unparseable versions) are treated as
// "not newer" so we never nudge or clobber a local dev binary.
func isNewer(latest, current string) bool {
	l, c := normalizeSemver(latest), normalizeSemver(current)
	if l == "" || c == "" {
		return false
	}
	return semver.Compare(l, c) > 0
}

// latestVersion fetches the latest published jnh-v* release tag. When base is a
// GitHub repository URL, it queries the GitHub Releases API and filters out
// drafts, prereleases, and non-CLI tags (such as server v* releases). Otherwise
// it reads <base>/cli/stable.txt for custom static mirrors.
func latestVersion(ctx context.Context, base string) (string, error) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if owner, repo, ok := parseGitHubRepo(base); ok {
		return latestGitHubVersion(ctx, owner, repo)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/cli/stable.txt", nil)
	if err != nil {
		return "", err
	}
	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("stable.txt: %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

type githubRelease struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

func latestGitHubVersion(ctx context.Context, owner, repo string) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=30", strings.TrimRight(githubAPIBase, "/"), owner, repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "jnh")
	if tok := githubAuthToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github releases (%s/%s): %s", owner, repo, resp.Status)
	}
	var releases []githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&releases); err != nil {
		return "", fmt.Errorf("decode github releases: %w", err)
	}
	var bestTag, bestSemver string
	for _, r := range releases {
		if r.Draft || r.Prerelease || !strings.HasPrefix(r.TagName, "jnh-v") {
			continue
		}
		sv := normalizeSemver(r.TagName)
		if sv == "" {
			continue
		}
		if bestTag == "" || semver.Compare(sv, bestSemver) > 0 {
			bestTag = r.TagName
			bestSemver = sv
		}
	}
	if bestTag == "" {
		return "", fmt.Errorf("no published jnh-v* release found in %s/%s", owner, repo)
	}
	return bestTag, nil
}

func githubAuthToken() string {
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		return tok
	}
	return strings.TrimSpace(os.Getenv("GH_TOKEN"))
}

func installScriptURL(base string) string {
	if owner, repo, ok := parseGitHubRepo(base); ok {
		return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/main/jnh/install.sh", owner, repo)
	}
	return strings.TrimRight(base, "/") + "/install.sh"
}

func releaseAssetDir(base, ver string) string {
	base = strings.TrimRight(base, "/")
	if _, _, ok := parseGitHubRepo(base); ok {
		return base + "/releases/download/" + ver
	}
	return base + "/cli/" + ver
}

// assetBase returns the version-scoped asset stem for the running platform,
// e.g. "jnh-v1.2.3-linux-amd64". Windows ships a .zip, everything else a
// .tar.gz.
func assetBase(ver string) string {
	return fmt.Sprintf("%s-%s-%s", ver, runtime.GOOS, runtime.GOARCH)
}

// updateStatePath returns ~/.config/jennah/update-check, colocated with the
// credentials file so both live under the same 0700 config dir.
func updateStatePath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "jennah", "update-check"), nil
}

type updateState struct {
	LastCheck int64  `json:"last_check"` // unix seconds
	Latest    string `json:"latest"`     // last-seen published tag
}

// MaybeNotifyUpdate prints a one-line nudge to stderr when a newer release is
// available. It self-gates: it is a no-op for dev builds, when JNH_NO_UPDATE
// is set, and more often than updateCheckInterval. All failures are silent so
// the check never interferes with the actual command.
func MaybeNotifyUpdate(ctx context.Context) {
	if params.Version == "dev" || os.Getenv("JNH_NO_UPDATE") != "" {
		return
	}
	statePath, err := updateStatePath()
	if err != nil {
		return
	}
	var st updateState
	if b, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	now := time.Now().Unix()
	if now-st.LastCheck < int64(updateCheckInterval.Seconds()) {
		// Still nudge from cached state if we already know one is newer.
		if isNewer(st.Latest, params.Version) {
			printUpdateNotice(st.Latest)
		}
		return
	}

	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	latest, err := latestVersion(cctx, DefaultBaseURL())
	if err != nil {
		return // offline / slow: try again next interval, stay quiet.
	}
	st = updateState{LastCheck: now, Latest: latest}
	if b, err := json.Marshal(st); err == nil {
		if dir := filepath.Dir(statePath); dir != "" {
			_ = os.MkdirAll(dir, 0o700)
		}
		_ = os.WriteFile(statePath, b, 0o600)
	}
	if isNewer(latest, params.Version) {
		printUpdateNotice(latest)
	}
}

func printUpdateNotice(latest string) {
	fmt.Fprintf(stderr, "A new version of jnh is available: %s (you have %s). Run `jnh upgrade` to update.\n", latest, params.Version)
}

// UpgradeCmd downloads the latest published release for the running platform,
// verifies its checksum, and atomically replaces the running binary.
func UpgradeCmd() *cobra.Command {
	var force bool
	c := &cobra.Command{
		Use:         "upgrade",
		Short:       "Update jnh to the latest version",
		Annotations: noStructuredOutput(),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			base := strings.TrimRight(params.BaseURL, "/")

			latest, err := latestVersion(ctx, base)
			if err != nil {
				return fmt.Errorf("check latest version: %w", err)
			}
			if !force && params.Version != "dev" && !isNewer(latest, params.Version) {
				fmt.Fprintf(stdout, "Already up to date (%s).\n", params.Version)
				return nil
			}

			fmt.Fprintf(stdout, "Updating jnh %s -> %s ...\n", params.Version, latest)
			bin, err := downloadBinary(ctx, base, latest)
			if err != nil {
				return err
			}
			if err := selfupdate.Apply(bytes.NewReader(bin), selfupdate.Options{}); err != nil {
				if errors.Is(err, os.ErrPermission) {
					exe, _ := os.Executable()
					return fmt.Errorf("cannot replace %s (permission denied); re-run with sudo or reinstall: curl -fsSL %s | bash", exe, installScriptURL(base))
				}
				return fmt.Errorf("apply update: %w", err)
			}
			fmt.Fprintf(stdout, "Updated to %s.\n", latest)
			return nil
		},
	}
	c.Flags().BoolVar(&force, "force", false, "reinstall even if already up to date")
	return c
}

// downloadBinary fetches the version-scoped release archive for the running
// platform, verifies it against the published checksums, and returns the
// extracted jnh binary bytes.
func downloadBinary(ctx context.Context, base, ver string) ([]byte, error) {
	stem := assetBase(ver)
	win := runtime.GOOS == "windows"
	asset := stem + ".tar.gz"
	if win {
		asset = stem + ".zip"
	}
	dir := releaseAssetDir(base, ver)

	archive, err := httpGet(ctx, dir+"/"+asset)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", asset, err)
	}
	if err := verifyChecksum(ctx, dir+"/checksums.txt", asset, archive); err != nil {
		return nil, err
	}
	if win {
		return extractZip(archive, "jnh.exe")
	}
	return extractTarGz(archive, "jnh")
}

// httpGet fetches url and returns the full body, failing on non-200.
func httpGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// verifyChecksum downloads the checksums manifest and confirms archive's SHA-256
// matches the entry for asset. A "<hex>  <asset>" line format matches sha256sum.
func verifyChecksum(ctx context.Context, url, asset string, archive []byte) error {
	manifest, err := httpGet(ctx, url)
	if err != nil {
		return fmt.Errorf("download checksums: %w", err)
	}
	var want string
	for _, line := range strings.Split(string(manifest), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == asset {
			want = fields[0]
			break
		}
	}
	if want == "" {
		return fmt.Errorf("no checksum for %s", asset)
	}
	sum := sha256.Sum256(archive)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", asset, got, want)
	}
	return nil
}

// extractTarGz returns the named file's bytes from a gzip-compressed tarball.
func extractTarGz(archive []byte, name string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if filepath.Base(hdr.Name) == name {
			return io.ReadAll(tr)
		}
	}
	return nil, fmt.Errorf("%s not found in archive", name)
}

// extractZip returns the named file's bytes from a zip archive.
func extractZip(archive []byte, name string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if filepath.Base(f.Name) == name {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(rc)
		}
	}
	return nil, fmt.Errorf("%s not found in archive", name)
}
