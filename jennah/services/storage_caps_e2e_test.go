package services

import (
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestStorageCapabilities_E2E_PhysicalTimeTravelRefusal(t *testing.T) {
	pgBundle, err := jstorage.NewBundle(jstorage.DriverPostgres, nil)
	if err != nil {
		t.Fatalf("NewBundle(postgres): %v", err)
	}

	t.Run("QueryMemory and InspectMemory refuse as_of when PhysicalTimeTravel is false", func(t *testing.T) {
		fx := newTokenFixture(t, &scriptedModel{})
		fx.memory.appdata.Storage = pgBundle

		_, err := fx.memory.QueryMemory(fx.caller, &agentpb.QueryMemoryRequest{
			ScopeId: fx.scopeID,
			AsOf:    timestamppb.New(time.Now().Add(-time.Minute)),
			Log:     &agentpb.LogQuery{Limit: 1},
		})
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("QueryMemory(as_of) code = %v (%v), want Unimplemented", status.Code(err), err)
		}

		_, err = fx.memory.InspectMemory(fx.caller, &agentpb.InspectMemoryRequest{
			ScopeId: fx.scopeID,
			AsOf:    timestamppb.New(time.Now().Add(-time.Minute)),
			Log:     &agentpb.InspectLog{Limit: 1},
		})
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("InspectMemory(as_of) code = %v (%v), want Unimplemented", status.Code(err), err)
		}
	})

	t.Run("QueryData refuses staleness when PhysicalTimeTravel is false", func(t *testing.T) {
		s, caller := newDataService(t)
		s.appdata.Storage = pgBundle

		_, err := s.QueryData(caller, &datastorepb.QueryDataRequest{
			DatasetId: dqDataset,
			Staleness: &datastorepb.ReadStaleness{
				Mode: &datastorepb.ReadStaleness_MaxStaleness{
					MaxStaleness: durationpb.New(5 * time.Second),
				},
			},
			Relational: &datastorepb.RelationalQuery{
				Table:  "orders",
				Select: []string{"order_id"},
				Limit:  1,
			},
		})
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("QueryData(staleness) code = %v (%v), want Unimplemented", status.Code(err), err)
		}
	})
}
