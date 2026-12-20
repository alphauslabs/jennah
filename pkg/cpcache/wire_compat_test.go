package cpcache

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDeltaWireCompat_UnmarshalOlderPayload(t *testing.T) {
	const fixture = `[
		{
			"table": "Enterprises",
			"key": "ent-1",
			"op": "upsert",
			"row": {
				"enterpriseId": "ent-1",
				"trialEndsAt": "2026-12-31T00:00:00Z",
				"tier": "pro"
			},
			"commitTs": "2026-12-01T00:00:00Z"
		},
		{
			"table": "ApiKeys",
			"key": "hash-1",
			"op": "upsert",
			"row": {
				"keyId": "key-1",
				"enterpriseId": "ent-1",
				"createdByUserId": "user-1",
				"expiresAt": "2027-01-01T00:00:00Z",
				"revokedAt": "0001-01-01T00:00:00Z",
				"scopes": ["memory:read"]
			},
			"commitTs": "2026-12-01T00:00:01Z"
		},
		{
			"table": "AgentDirectory",
			"key": "ent-1\u0000agent-1",
			"op": "upsert",
			"row": {
				"enterpriseId": "ent-1",
				"agentInstanceId": "agent-1",
				"agentName": "alpha",
				"region": "us-central1",
				"status": "READY",
				"createdAt": "2026-12-01T00:00:00Z"
			},
			"commitTs": "2026-12-01T00:00:02Z"
		},
		{
			"table": "Memberships",
			"key": "user-1\u0000ent-1",
			"op": "upsert",
			"row": {
				"membershipRole": "admin"
			},
			"commitTs": "2026-12-01T00:00:03Z"
		},
		{
			"table": "Roles",
			"key": "ent-1\u0000role-1",
			"op": "upsert",
			"row": {
				"permissions": ["memory:read"]
			},
			"commitTs": "2026-12-01T00:00:04Z"
		},
		{
			"table": "DatasetDirectory",
			"key": "ent-1\u0000ds-1",
			"op": "upsert",
			"row": {
				"enterpriseId": "ent-1",
				"datasetId": "ds-1",
				"location": "us-central1",
				"database": "db0001",
				"status": "READY",
				"createdAt": "2026-12-01T00:00:00Z"
			},
			"commitTs": "2026-12-01T00:00:05Z"
		}
	]`

	var deltas []Delta
	if err := json.Unmarshal([]byte(fixture), &deltas); err != nil {
		t.Fatalf("unmarshal N-1 deltas: %v", err)
	}
	c := New()
	for _, d := range deltas {
		c.Apply(d)
	}

	if row, ok := c.LookupEnterprise("ent-1"); !ok || row.Tier != "pro" || !row.GatewayPlanEndedAt.IsZero() {
		t.Errorf("enterprise lookup = (%+v, %v), want tier=pro and zero GatewayPlanEndedAt", row, ok)
	}
	if row, ok := c.LookupAPIKey("hash-1"); !ok || row.KeyID != "key-1" || row.EnterpriseID != "ent-1" {
		t.Errorf("apikey lookup = (%+v, %v), want key-1/ent-1", row, ok)
	}
	if row, ok := c.LookupAgent("ent-1", "agent-1"); !ok || row.AgentName != "alpha" || row.Region != "us-central1" {
		t.Errorf("agent lookup = (%+v, %v), want alpha/us-central1", row, ok)
	}
	if row, ok := c.LookupMembership("user-1", "ent-1"); !ok || row.MembershipRole != "admin" {
		t.Errorf("membership lookup = (%+v, %v), want admin", row, ok)
	}
	if row, ok := c.LookupRole("ent-1", "role-1"); !ok || len(row.Permissions) != 1 || row.Permissions[0] != "memory:read" {
		t.Errorf("role lookup = (%+v, %v), want [memory:read]", row, ok)
	}
	if row, ok := c.LookupDataset("ent-1", "ds-1"); !ok || row.Database != "db0001" || row.Location != "us-central1" {
		t.Errorf("dataset lookup = (%+v, %v), want db0001/us-central1", row, ok)
	}
}

func TestDeltaWireCompat_IgnoresUnknownFutureFields(t *testing.T) {
	const raw = `{
		"table": "Enterprises",
		"key": "ent-future",
		"op": "upsert",
		"futureTopLevelField": "v999",
		"row": {
			"enterpriseId": "ent-future",
			"trialEndsAt": "2027-06-01T00:00:00Z",
			"tier": "team",
			"futureNestedField": {"enabled": true}
		},
		"commitTs": "2027-01-01T00:00:00Z"
	}`

	var d Delta
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatalf("unmarshal delta with unknown fields: %v", err)
	}
	c := New()
	c.Apply(d)
	row, ok := c.LookupEnterprise("ent-future")
	if !ok || row.Tier != "team" || row.EnterpriseID != "ent-future" {
		t.Fatalf("lookup after unknown-field delta = (%+v, %v), want ent-future/team", row, ok)
	}
}

func TestDeltaWireCompat_JSONTagStability(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	d := Delta{
		Table:    TableEnterprises,
		Key:      "ent-1",
		Op:       OpUpsert,
		CommitTs: now,
		Row: Row{
			EnterpriseID:       "ent-1",
			TrialEndsAt:        now,
			Tier:               "pro",
			GatewayPlanEndedAt: now,
			KeyID:              "key-1",
			AgentInstanceID:    "agent-1",
			MembershipRole:     "admin",
			Permissions:        []string{"memory:read"},
			DatasetID:          "ds-1",
			Location:           "us-central1",
			Database:           "db0001",
		},
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"table", "key", "op", "row", "commitTs"} {
		if _, ok := top[k]; !ok {
			t.Errorf("missing top-level JSON key %q in %s", k, b)
		}
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal(top["row"], &row); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{
		"enterpriseId", "tier", "trialEndsAt", "gatewayPlanEndedAt", "keyId", "agentInstanceId",
		"membershipRole", "permissions", "datasetId", "location", "database",
	} {
		if _, ok := row[k]; !ok {
			t.Errorf("missing row JSON key %q in %s", k, top["row"])
		}
	}
}
