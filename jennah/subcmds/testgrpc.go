package subcmds

import (
	"context"
	"log/slog"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// TestGrpcCmd dials the local jennah/auth/v1 gRPC server (started by `run`) and
// calls the WhoAmI RPC, printing the caller info it returns.
func TestGrpcCmd() *cobra.Command {
	var addr string

	cmd := &cobra.Command{
		Use:   "testgrpc",
		Short: "Test the local jennah/auth/v1 gRPC server (Dial + WhoAmI RPC)",
		Long:  `Test the local jennah/auth/v1 gRPC server by dialing it and calling the WhoAmI RPC.`,
		Run: func(cmd *cobra.Command, args []string) {
			conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				slog.Error("grpc.NewClient failed", "addr", addr, "err", err)
				return
			}

			defer conn.Close()

			client := authpb.NewAuthServiceClient(conn)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			resp, err := client.WhoAmI(ctx, &authpb.WhoAmIRequest{})
			if err != nil {
				slog.Error("WhoAmI RPC failed", "addr", addr, "err", err)
				return
			}

			slog.Info("WhoAmI RPC ok", "addr", addr, "caller", resp.GetIdentity())
		},
	}

	cmd.Flags().SortFlags = false
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8080", "Address of the jennah/auth/v1 gRPC server")
	return cmd
}
