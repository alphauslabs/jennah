package app

import (
	"context"
	"fmt"

	"cloud.google.com/go/spanner"
)

// DataPlaneClient resolves a Spanner client for a data-plane database path,
// satisfying agentstore.DataPlaneClientFn. The MainDB client is reused when a
// region's database is MainDB (the current single-instance setup); other
// database paths are dialed once and cached. Cached clients live for the process
// lifetime (Cloud Run instance), same as the MainDB client.
func (d *Data) DataPlaneClient(ctx context.Context, dbPath string) (*spanner.Client, error) {
	if dbPath == "" {
		return nil, fmt.Errorf("empty data-plane database path")
	}
	if dbPath == d.Config.MainDB() && d.SpannerClient != nil {
		return d.SpannerClient, nil
	}

	d.dpMu.Lock()
	defer d.dpMu.Unlock()
	if d.dpClients == nil {
		d.dpClients = make(map[string]*spanner.Client)
	}
	if c, ok := d.dpClients[dbPath]; ok {
		return c, nil
	}
	c, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("spanner client for data-plane %q: %w", dbPath, err)
	}
	d.dpClients[dbPath] = c
	return c, nil
}
