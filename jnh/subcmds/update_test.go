package subcmds

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestParseGitHubRepo(t *testing.T) {
	tests := []struct {
		base      string
		wantOwner string
		wantRepo  string
		wantOK    bool
	}{
		{"https://github.com/alphauslabs/jennah", "alphauslabs", "jennah", true},
		{"https://github.com/alphauslabs/jennah/", "alphauslabs", "jennah", true},
		{"https://github.com/alphauslabs/jennah.git", "alphauslabs", "jennah", true},
		{"https://storage.googleapis.com/jennah-cli-dist", "", "", false},
		{"https://mirror.internal/jennah", "", "", false},
		{"https://github.com/alphauslabs/jennah/releases", "", "", false},
	}
	for _, tc := range tests {
		owner, repo, ok := parseGitHubRepo(tc.base)
		if ok != tc.wantOK || owner != tc.wantOwner || repo != tc.wantRepo {
			t.Errorf("parseGitHubRepo(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.base, owner, repo, ok, tc.wantOwner, tc.wantRepo, tc.wantOK)
		}
	}
}

func TestLatestVersionGitHubReleases(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/alphauslabs/jennah/releases" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[
			{"tag_name": "v0.2.0", "draft": false, "prerelease": false},
			{"tag_name": "jnh-v0.65.0-rc.1", "draft": false, "prerelease": true},
			{"tag_name": "jnh-v0.66.0", "draft": true, "prerelease": false},
			{"tag_name": "jnh-v0.63.1", "draft": false, "prerelease": false},
			{"tag_name": "jnh-v0.64.0", "draft": false, "prerelease": false}
		]`)
	}))
	defer srv.Close()

	origAPI := githubAPIBase
	origClient := updateHTTPClient
	t.Cleanup(func() {
		githubAPIBase = origAPI
		updateHTTPClient = origClient
	})
	githubAPIBase = srv.URL
	updateHTTPClient = srv.Client()

	t.Setenv("GITHUB_TOKEN", "test-tok")
	t.Setenv("GH_TOKEN", "")

	got, err := latestVersion(context.Background(), "https://github.com/alphauslabs/jennah")
	if err != nil {
		t.Fatalf("latestVersion() error = %v", err)
	}
	if got != "jnh-v0.64.0" {
		t.Fatalf("latestVersion() = %q, want %q", got, "jnh-v0.64.0")
	}
	if gotAuth != "Bearer test-tok" {
		t.Fatalf("Authorization header = %q, want %q", gotAuth, "Bearer test-tok")
	}
}

func TestLatestVersionGitHubReleasesNoneFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"tag_name": "v0.1.2", "draft": false, "prerelease": false}]`)
	}))
	defer srv.Close()

	origAPI := githubAPIBase
	origClient := updateHTTPClient
	t.Cleanup(func() {
		githubAPIBase = origAPI
		updateHTTPClient = origClient
	})
	githubAPIBase = srv.URL
	updateHTTPClient = srv.Client()

	_, err := latestVersion(context.Background(), "https://github.com/alphauslabs/jennah")
	if err == nil || !strings.Contains(err.Error(), "no published jnh-v* release") {
		t.Fatalf("expected no published jnh-v* release error, got %v", err)
	}
}

func TestLatestVersionStaticMirror(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cli/stable.txt" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, "jnh-v0.64.0\n")
	}))
	defer srv.Close()

	origClient := updateHTTPClient
	t.Cleanup(func() { updateHTTPClient = origClient })
	updateHTTPClient = srv.Client()

	got, err := latestVersion(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("latestVersion(mirror) error = %v", err)
	}
	if got != "jnh-v0.64.0" {
		t.Fatalf("latestVersion(mirror) = %q, want %q", got, "jnh-v0.64.0")
	}
}

func TestDownloadBinaryGitHubAndMirror(t *testing.T) {
	ver := "jnh-v0.64.0"
	payload := []byte("fake-jnh-binary-bytes")
	asset, archive := buildTestArchive(t, ver, payload)
	sum := sha256.Sum256(archive)
	manifest := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset)

	cases := []struct {
		name     string
		base     string
		wantPath string
	}{
		{
			name:     "github releases",
			base:     "https://github.com/alphauslabs/jennah",
			wantPath: "/alphauslabs/jennah/releases/download/" + ver,
		},
		{
			name:     "custom mirror",
			base:     "https://mirror.internal/jennah",
			wantPath: "/jennah/cli/" + ver,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origClient := updateHTTPClient
			t.Cleanup(func() { updateHTTPClient = origClient })

			updateHTTPClient = &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case tc.wantPath + "/" + asset:
						return &http.Response{
							StatusCode: http.StatusOK,
							Status:     "200 OK",
							Body:       io.NopCloser(bytes.NewReader(archive)),
						}, nil
					case tc.wantPath + "/checksums.txt":
						return &http.Response{
							StatusCode: http.StatusOK,
							Status:     "200 OK",
							Body:       io.NopCloser(strings.NewReader(manifest)),
						}, nil
					default:
						return &http.Response{
							StatusCode: http.StatusNotFound,
							Status:     "404 Not Found",
							Body:       io.NopCloser(strings.NewReader("not found: " + req.URL.Path)),
						}, nil
					}
				}),
			}

			got, err := downloadBinary(context.Background(), tc.base, ver)
			if err != nil {
				t.Fatalf("downloadBinary() error = %v", err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("downloadBinary() = %q, want %q", got, payload)
			}
		})
	}
}

func TestInstallScriptURL(t *testing.T) {
	if got := installScriptURL("https://github.com/alphauslabs/jennah"); got != "https://raw.githubusercontent.com/alphauslabs/jennah/main/jnh/install.sh" {
		t.Fatalf("installScriptURL(github) = %q", got)
	}
	if got := installScriptURL("https://mirror.internal/jennah/"); got != "https://mirror.internal/jennah/install.sh" {
		t.Fatalf("installScriptURL(mirror) = %q", got)
	}
}

func buildTestArchive(t *testing.T, ver string, bin []byte) (string, []byte) {
	t.Helper()
	stem := assetBase(ver)
	var buf bytes.Buffer
	if runtime.GOOS == "windows" {
		zw := zip.NewWriter(&buf)
		w, err := zw.Create("jnh.exe")
		if err != nil {
			t.Fatalf("zip create: %v", err)
		}
		if _, err := w.Write(bin); err != nil {
			t.Fatalf("zip write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zip close: %v", err)
		}
		return stem + ".zip", buf.Bytes()
	}
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: "jnh",
		Mode: 0o755,
		Size: int64(len(bin)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(bin); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return stem + ".tar.gz", buf.Bytes()
}
