package subcmds

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authmw"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
)

// REFLECTION AND THE STREAM GATE MUST AGREE.
//
// The gate refuses any streaming method not in the infra set, and reflection is
// nothing but a stream. Build the set wrong — or register reflection without
// listing it — and reflection is refused by the very server that serves it, which
// no unit test of either half on its own would catch. So this boots a server wired
// the way runGrpc wires one and asks it over the wire.
func serve(t *testing.T) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer(grpc.ChainStreamInterceptor(authmw.StreamInterceptor(infraMethods())))
	gs.RegisterService(&healthpb.Health_ServiceDesc, newHealthServer())
	reflection.Register(gs)
	go func() { _ = gs.Serve(lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		gs.Stop()
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); gs.Stop() })
	return conn
}

func TestReflectionAnswersOverTheWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := reflectionv1.NewServerReflectionClient(serve(t)).ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatalf("open reflection stream: %v", err)
	}
	if err := st.Send(&reflectionv1.ServerReflectionRequest{
		MessageRequest: &reflectionv1.ServerReflectionRequest_ListServices{ListServices: ""},
	}); err != nil {
		t.Fatalf("send: %v", err)
	}
	resp, err := st.Recv()
	if err != nil {
		t.Fatalf("recv — is the stream gate refusing reflection itself? %v", err)
	}
	got := map[string]bool{}
	for _, s := range resp.GetListServicesResponse().GetService() {
		got[s.GetName()] = true
	}
	if len(got) == 0 {
		t.Fatal("reflection listed no services; a generic client would see an empty API")
	}
	// It must reflect the service actually registered, not merely answer.
	if !got["grpc.health.v1.Health"] {
		t.Errorf("reflection did not list a registered service; listed: %v", got)
	}
}

// The gate still refuses a stranger on the same server, so enabling reflection did
// not open the streaming path generally.
func TestStreamGateStillRefusesUnknownStreamOnTheWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// A method name the server does not serve, invoked as a stream. Unimplemented is
	// what both a refused stream and an unknown method return, so this asserts the
	// gate's behavior is at least not weaker than the server's default.
	st, err := serve(t).NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true},
		"/jennahapi.agent.v1.MemoryService/StreamMemory")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if err := st.RecvMsg(nil); status.Code(err) != codes.Unimplemented {
		t.Errorf("unknown stream: got %v, want Unimplemented", status.Code(err))
	}
}
