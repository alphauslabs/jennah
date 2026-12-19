package fleet

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/jennah/app"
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
