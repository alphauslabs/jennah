package storage

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestParseDriver(t *testing.T) {
	cases := []struct {
		in      string
		want    Driver
		wantErr bool
	}{
		{in: "spanner", want: DriverSpanner},
		{in: "  SPANNER ", want: DriverSpanner},
		{in: "postgres", want: DriverPostgres},
		{in: "postgresql", want: DriverPostgres},
		{in: "PostgreSQL", want: DriverPostgres},
		{in: "", wantErr: true},
		{in: "mysql", wantErr: true},
	}
	for _, tc := range cases {
		got, err := ParseDriver(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseDriver(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseDriver(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseDriver(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseVectorIndexMode(t *testing.T) {
	cases := []struct {
		in      string
		want    VectorIndexMode
		wantErr bool
	}{
		{in: "", want: VectorIndexExact},
		{in: "exact", want: VectorIndexExact},
		{in: " EXACT ", want: VectorIndexExact},
		{in: "hnsw", want: VectorIndexHNSW},
		{in: "ivfflat", wantErr: true},
	}
	for _, tc := range cases {
		got, err := ParseVectorIndexMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseVectorIndexMode(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseVectorIndexMode(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseVectorIndexMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCapabilitiesFor(t *testing.T) {
	sp, err := CapabilitiesFor(DriverSpanner)
	if err != nil {
		t.Fatalf("CapabilitiesFor(spanner): %v", err)
	}
	if !sp.PhysicalTimeTravel || !sp.MultiRegionRouting || !sp.NativeRowTTL || !sp.LexicalSearch || !sp.VectorSearch {
		t.Fatalf("unexpected spanner capabilities: %+v", sp)
	}

	pg, err := CapabilitiesFor(DriverPostgres)
	if err != nil {
		t.Fatalf("CapabilitiesFor(postgres): %v", err)
	}
	if pg.PhysicalTimeTravel || pg.MultiRegionRouting || pg.NativeRowTTL {
		t.Fatalf("expected postgres time-travel, multi-region, and native TTL to be false: %+v", pg)
	}
	if !pg.LexicalSearch || !pg.VectorSearch {
		t.Fatalf("expected postgres lexical and vector search to be true: %+v", pg)
	}

	if _, err := CapabilitiesFor(Driver("unknown")); err == nil {
		t.Fatal("CapabilitiesFor(unknown) = nil error, want error")
	}
}

func TestRegistryOpenAndClose(t *testing.T) {
	// Snapshot and restore global registry state so tests stay isolated.
	registryMu.Lock()
	saved := make(map[Driver]Opener, len(registry))
	for k, v := range registry {
		saved[k] = v
	}
	registry = map[Driver]Opener{}
	registryMu.Unlock()
	t.Cleanup(func() {
		registryMu.Lock()
		registry = saved
		registryMu.Unlock()
	})

	if _, err := Open(context.Background(), Config{Driver: DriverPostgres}); !errors.Is(err, ErrDriverNotRegistered) {
		t.Fatalf("Open(unregistered postgres) err = %v, want ErrDriverNotRegistered", err)
	}

	closed := false
	Register(DriverPostgres, func(_ context.Context, cfg Config) (*Bundle, error) {
		return &Bundle{
			Close: func() error {
				closed = true
				return nil
			},
		}, nil
	})
	Register(DriverSpanner, func(_ context.Context, cfg Config) (*Bundle, error) {
		return NewBundle(DriverSpanner, nil)
	})

	if got := RegisteredDrivers(); !slices.Equal(got, []Driver{DriverPostgres, DriverSpanner}) {
		t.Fatalf("RegisteredDrivers() = %v, want [postgres spanner]", got)
	}

	b, err := Open(context.Background(), Config{Driver: DriverPostgres})
	if err != nil {
		t.Fatalf("Open(postgres): %v", err)
	}
	if b.Driver != DriverPostgres {
		t.Fatalf("Driver = %q, want %q", b.Driver, DriverPostgres)
	}
	if b.Capabilities.PhysicalTimeTravel || !b.Capabilities.VectorSearch {
		t.Fatalf("unexpected auto-filled capabilities: %+v", b.Capabilities)
	}
	if err := b.CloseBundle(); err != nil {
		t.Fatalf("CloseBundle: %v", err)
	}
	if !closed {
		t.Fatal("expected Close hook to run")
	}

	var nilBundle *Bundle
	if err := nilBundle.CloseBundle(); err != nil {
		t.Fatalf("nil CloseBundle: %v", err)
	}
}
