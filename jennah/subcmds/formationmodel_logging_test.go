package subcmds

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// add-byo-anthropic-formation-model, task 6.3: a SetFormationModel request carries
// a Claude API key, and no interceptor of the server's chain may write it to the
// log, on success or on failure, at any verbosity.

const loggedKey = "sk-ant-api03-LOGTESTKEYabcdefghijklmnopqrstuvwxyz0123456789-wxyz"

// keySink is a MemoryService whose SetFormationModel answers as scripted, so the
// chain is exercised on both an OK and an error result.
type keySink struct {
	agentpb.UnimplementedMemoryServiceServer
	fail bool
	got  string
}

func (k *keySink) SetFormationModel(_ context.Context, in *agentpb.SetFormationModelRequest) (*agentpb.SetFormationModelResponse, error) {
	k.got = in.GetModel().GetAnthropic().GetApiKey()
	if k.fail {
		return nil, status.Error(codes.FailedPrecondition, "probe failed")
	}
	return &agentpb.SetFormationModelResponse{Model: &agentpb.FormationModel{
		Provider:  agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC,
		Anthropic: &agentpb.AnthropicFormationModel{Model: "claude-sonnet-5-5", ApiKeyHint: "wxyz"},
	}}, nil
}

// captureGlog sends everything glog writes, at every verbosity, to a buffer until
// the returned function is called, which restores the previous settings.
func captureGlog(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prevStderr := os.Stderr
	prev := map[string]string{}
	for name, v := range map[string]string{"logtostderr": "true", "v": "10"} {
		prev[name] = flag.Lookup(name).Value.String()
		if err := flag.Set(name, v); err != nil {
			t.Fatal(err)
		}
	}
	os.Stderr = w
	var buf bytes.Buffer
	copied := make(chan struct{})
	go func() { io.Copy(&buf, r); close(copied) }()
	return func() string {
		glog.Flush()
		os.Stderr = prevStderr
		w.Close()
		<-copied
		for name, v := range prev {
			flag.Set(name, v)
		}
		return buf.String()
	}
}

func testSigner(t *testing.T) *token.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	s, err := token.NewSigner(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), "jennah", "jennah", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSetFormationModelKeyIsNeverLogged(t *testing.T) {
	signer := testSigner(t)
	appdata := &app.Data{TokenSigner: signer}
	sink := &keySink{}
	gs := grpc.NewServer(grpc.ChainUnaryInterceptor(unaryInterceptors(appdata)...))
	agentpb.RegisterMemoryServiceServer(gs, sink)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go gs.Serve(l)
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	client := agentpb.NewMemoryServiceClient(conn)

	tok, err := signer.Mint("u-admin", "admin@x.com", "google", "ent-1", "pro", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	authed := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+tok)
	req := &agentpb.SetFormationModelRequest{Model: &agentpb.FormationModel{
		Provider:  agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC,
		Anthropic: &agentpb.AnthropicFormationModel{Model: "claude-sonnet-5-5", ApiKey: loggedKey},
	}}

	logs := captureGlog(t)
	if _, err := client.SetFormationModel(authed, req); err != nil {
		logs()
		t.Fatalf("authenticated set: %v", err)
	}
	sink.fail = true
	if _, err := client.SetFormationModel(authed, req); status.Code(err) != codes.FailedPrecondition {
		logs()
		t.Fatalf("failing set: %v", err)
	}
	// Unauthenticated and with a bad token: the refusals log too.
	client.SetFormationModel(context.Background(), req)
	client.SetFormationModel(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer not-a-token"), req)
	out := logs()

	if sink.got != loggedKey {
		t.Fatalf("the handler did not receive the key; the test exercised nothing")
	}
	if !strings.Contains(out, "SetFormationModel") {
		t.Fatalf("captured no log lines for the calls; the capture is not working:\n%s", out)
	}
	for _, needle := range []string{loggedKey, loggedKey[:len(loggedKey)-4], "LOGTESTKEY"} {
		if strings.Contains(out, needle) {
			t.Errorf("the interceptor chain logged the API key:\n%s", out)
			break
		}
	}
}
