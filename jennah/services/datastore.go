package services

import (
	"context"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/jennah/app"
)

// This file registers the three application-datastore services (add-app-datastore)
// so their routes exist and every authorization layer governs them from the day
// the surface is announced, ahead of the handlers themselves.
//
// That ordering is the design's, not an accident of scheduling. Authorization is
// fail-closed: an unmapped method is denied, an unclassified one fails a coverage
// guard, and a dataset-scoped method that is neither gated nor a declared filtered
// listing fails another. Those guards enumerate the methods the server actually
// SERVES, so they can only be satisfied once the services are registered — and
// registering them now means every one of them is already true before a single row
// can be read or written. A handler filled in later inherits an enforced surface
// rather than having to remember to join one.
//
// Until a handler is implemented it answers Unimplemented, via the generated
// Unimplemented*Server embeds. This mirrors BillingService, which is likewise
// listed unconditionally: an unregistered service 404s at the gateway, where an
// unimplemented one answers Unimplemented — the more legible failure of the two.

// datasetService implements jennah/datastore/v1 DatasetService: the lifecycle
// control plane for an enterprise's application datasets (create/get/list/delete,
// location selection, directory registration, and dataset -> data-plane-database
// placement).
//
// EnterpriseId comes from the verified credential and DatasetId from the route,
// never from a request body — the same tenancy rule the agent plane applies to
// AgentInstanceId.
type datasetService struct {
	ctx     context.Context
	appdata *app.Data

	datastorepb.UnimplementedDatasetServiceServer
}

// NewDataset returns the DatasetService implementation, for registration on the
// gRPC server.
func NewDataset(ctx context.Context, appdata *app.Data) datastorepb.DatasetServiceServer {
	return &datasetService{ctx: ctx, appdata: appdata}
}

// schemaService implements jennah/datastore/v1 SchemaService: the tenant-facing
// schema catalog (declare/evolve a dataset's tables, read its logical schema).
//
// It owns the logical -> physical identifier mapping that keeps the platform's
// no-raw-caller-identifier guarantee intact now that schemas are tenant-defined:
// callers name logical objects, the catalog mints the physical ones, and a name
// the catalog does not hold is not-found rather than a fallthrough to
// interpolation.
type schemaService struct {
	ctx     context.Context
	appdata *app.Data

	datastorepb.UnimplementedSchemaServiceServer
}

// NewSchema returns the SchemaService implementation, for registration on the
// gRPC server.
func NewSchema(ctx context.Context, appdata *app.Data) datastorepb.SchemaServiceServer {
	return &schemaService{ctx: ctx, appdata: appdata}
}

// dataService implements jennah/datastore/v1 DataService: the structured,
// fully-parameterized row transport over a dataset (data:commit / data:query),
// the application-plane analog of MemoryService.
//
// Both RPCs are structured rather than SQL passthrough: the compiler resolves
// logical identifiers through the catalog, injects the (EnterpriseId, DatasetId)
// clamp into every table pattern, and binds every caller value as a parameter.
type dataService struct {
	ctx     context.Context
	appdata *app.Data

	datastorepb.UnimplementedDataServiceServer
}

// NewData returns the DataService implementation, for registration on the gRPC
// server.
func NewData(ctx context.Context, appdata *app.Data) datastorepb.DataServiceServer {
	return &dataService{ctx: ctx, appdata: appdata}
}
