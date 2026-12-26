package fleet

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/gateway"
	cloudevents "github.com/cloudevents/sdk-go/v2"
)

func TestBroadcastHandler_UnknownTypeDoesNotPanic(t *testing.T) {
	ev := cloudevents.NewEvent()
	ev.SetID("evt-future")
	ev.SetSource("test")
	ev.SetType("CTRL_BROADCAST_FUTURE_V999")
	if err := ev.SetData(cloudevents.ApplicationJSON, map[string]any{"future": true}); err != nil {
		t.Fatal(err)
	}
	msg, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	_, err = BroadcastHandler(&app.Data{}, msg)
	if err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("got err=%v, want unsupported type error", err)
	}
}

func TestBroadcastHandler_CatalogInvalidationIgnoresExtraFields(t *testing.T) {
	const raw = `{"enterpriseId":"ent-1","datasetId":"ds-1","futureField":123}`
	var got catalogInvalidation
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal catalogInvalidation with extra field: %v", err)
	}
	if got.EnterpriseID != "ent-1" || got.DatasetID != "ds-1" {
		t.Fatalf("got %+v, want ent-1/ds-1", got)
	}
}

func TestBroadcastHandler_GatewayInvalidation(t *testing.T) {
	srv, err := gateway.NewServer(gateway.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	gwAuth := gateway.NewGatewayAuthenticator(gateway.GatewayAuthConfig{})
	appdata := &app.Data{GatewayServer: srv, GatewayAuth: gwAuth}

	send := func(payload map[string]any) error {
		t.Helper()
		ev := cloudevents.NewEvent()
		ev.SetID("evt-gw")
		ev.SetSource("test")
		ev.SetType(CtrlBroadcastGatewayInvalidate)
		if err := ev.SetData(cloudevents.ApplicationJSON, payload); err != nil {
			t.Fatal(err)
		}
		msg, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		_, err = BroadcastHandler(appdata, msg)
		return err
	}

	// Valid kinds succeed (including extra future fields).
	if err := send(map[string]any{"kind": GatewayInvalidateConfig, "enterpriseId": "ent-1", "extra": true}); err != nil {
		t.Fatalf("config invalidation failed: %v", err)
	}
	if err := send(map[string]any{"kind": GatewayInvalidatePrices, "enterpriseId": "ent-1"}); err != nil {
		t.Fatalf("prices invalidation failed: %v", err)
	}
	if err := send(map[string]any{"kind": GatewayInvalidateToken, "enterpriseId": "ent-1", "tokenId": "tok-1"}); err != nil {
		t.Fatalf("token invalidation failed: %v", err)
	}
	if err := send(map[string]any{"kind": GatewayInvalidateUsage, "enterpriseId": "ent-1", "extra": true}); err != nil {
		t.Fatalf("usage invalidation failed: %v", err)
	}

	// Unknown kind is ignored without error.
	if err := send(map[string]any{"kind": "future_kind", "enterpriseId": "ent-1"}); err != nil {
		t.Fatalf("unknown kind should be ignored, got err=%v", err)
	}

	// Missing tenancy keys return an error.
	if err := send(map[string]any{"kind": GatewayInvalidateConfig}); err == nil {
		t.Fatal("expected error for missing enterpriseId on config invalidation")
	}
	if err := send(map[string]any{"kind": GatewayInvalidatePrices}); err == nil {
		t.Fatal("expected error for missing enterpriseId on prices invalidation")
	}
	if err := send(map[string]any{"kind": GatewayInvalidateToken, "enterpriseId": "ent-1"}); err == nil {
		t.Fatal("expected error for missing tokenId on token invalidation")
	}
	if err := send(map[string]any{"kind": GatewayInvalidateUsage}); err == nil {
		t.Fatal("expected error for missing enterpriseId on usage invalidation")
	}

	// Nil GatewayServer / GatewayAuth are safe no-ops.
	emptyApp := &app.Data{}
	for _, payload := range []map[string]any{
		{"kind": GatewayInvalidateToken, "enterpriseId": "ent-1", "tokenId": "tok-1"},
		{"kind": GatewayInvalidateUsage, "enterpriseId": "ent-1"},
	} {
		ev := cloudevents.NewEvent()
		ev.SetID("evt-nil")
		ev.SetSource("test")
		ev.SetType(CtrlBroadcastGatewayInvalidate)
		if err := ev.SetData(cloudevents.ApplicationJSON, payload); err != nil {
			t.Fatal(err)
		}
		msg, _ := json.Marshal(ev)
		if _, err := BroadcastHandler(emptyApp, msg); err != nil {
			t.Fatalf("nil gateway fields should be no-op for %v, got %v", payload, err)
		}
	}
}
