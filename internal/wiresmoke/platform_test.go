package wiresmoke

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
)

func TestListLocationsDatasetEmbeddingDimensions(t *testing.T) {
	SetProgressWriter(io.Discard)
	defer SetProgressWriter(defaultProgressWriter())

	tests := []struct {
		name    string
		dim     int32
		wantErr string
	}{
		{name: "zero means byo vectors only", dim: 0},
		{name: "positive managed width", dim: 3072},
		{name: "negative width fails", dim: -1, wantErr: "negative embedding width"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != LocationsPath {
					http.NotFound(w, r)
					return
				}
				writeProtoJSON(w, http.StatusOK, &platformpb.ListLocationsResponse{
					Locations: []*platformpb.Location{
						{
							Id: "us-east-1",
							Datasets: &platformpb.DatasetSupport{
								IsDefault:           true,
								EmbeddingDimensions: tc.dim,
							},
						},
					},
				})
			}))
			defer srv.Close()

			env := NewEnv(Config{Endpoint: srv.URL, Token: "test-token"})
			err := caseListLocations(context.Background(), env)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("caseListLocations unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("caseListLocations err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
