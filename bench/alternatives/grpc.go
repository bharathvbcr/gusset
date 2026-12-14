package alternatives

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// SpinServiceMethod is the full gRPC method path for the Spin RPC.
const SpinServiceMethod = "/ffibench.SpinService/Spin"

// SpinServer is the server interface registered with gRPC.
type SpinServer interface {
	Spin(context.Context, *wrapperspb.UInt64Value) (*wrapperspb.UInt64Value, error)
}

func spinHandler(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := new(wrapperspb.UInt64Value)
	if err := dec(in); err != nil {
		return nil, err
	}
	if interceptor == nil {
		return srv.(SpinServer).Spin(ctx, in)
	}
	info := &grpc.UnaryServerInfo{
		Server:     srv,
		FullMethod: SpinServiceMethod,
	}
	handler := func(ctx context.Context, req any) (any, error) {
		return srv.(SpinServer).Spin(ctx, req.(*wrapperspb.UInt64Value))
	}
	return interceptor(ctx, in, info, handler)
}

// SpinServiceDesc is the manual gRPC service descriptor using standard Protobuf
// wrapperspb.UInt64Value messages so no protoc codegen is required.
var SpinServiceDesc = grpc.ServiceDesc{
	ServiceName: "ffibench.SpinService",
	HandlerType: (*SpinServer)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "Spin",
			Handler:    spinHandler,
		},
	},
	Streams:  []grpc.StreamDesc{},
	Metadata: "ffibench/spin.proto",
}

// RegisterSpinServer registers srv on s.
func RegisterSpinServer(s *grpc.Server, srv SpinServer) {
	s.RegisterService(&SpinServiceDesc, srv)
}

// DefaultGRPCWorkerPath returns the path to the compiled grpcworker binary.
func DefaultGRPCWorkerPath() string {
	if p := os.Getenv("FFIBENCH_GRPC_WORKER"); p != "" {
		return p
	}
	return filepath.Join("bin", "grpcworker")
}

// GRPCClient manages an out-of-process gRPC sidecar connected over a persistent
// Unix domain socket channel.
type GRPCClient struct {
	cmd     *exec.Cmd
	conn    *grpc.ClientConn
	sockDir string
}

// StartGRPC starts the grpcworker sidecar on a fresh Unix domain socket and
// establishes a persistent gRPC client connection.
func StartGRPC(ctx context.Context, workerPath string) (*GRPCClient, error) {
	if workerPath == "" {
		workerPath = DefaultGRPCWorkerPath()
	}
	absWorker, err := filepath.Abs(workerPath)
	if err != nil {
		return nil, fmt.Errorf("grpc: resolve worker %q: %w", workerPath, err)
	}
	if _, err := os.Stat(absWorker); err != nil {
		return nil, fmt.Errorf("grpc: worker binary %q not found (build with `go build -o bin/grpcworker ./cmd/grpcworker`): %w", absWorker, err)
	}

	sockDir, err := os.MkdirTemp("", "gusset-grpc-*")
	if err != nil {
		return nil, fmt.Errorf("grpc: mktemp: %w", err)
	}
	sockPath := filepath.Join(sockDir, "spin.sock")

	cmd := exec.Command(absWorker, "-sock", sockPath)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(sockDir)
		return nil, fmt.Errorf("grpc: start worker: %w", err)
	}

	// Wait for the Unix socket to accept connections.
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, dialErr := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
		if dialErr == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			_ = os.RemoveAll(sockDir)
			return nil, fmt.Errorf("grpc: worker did not listen on %s: %w", sockPath, dialErr)
		}
		time.Sleep(10 * time.Millisecond)
	}

	conn, err := grpc.NewClient(
		"unix://"+sockPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(sockDir)
		return nil, fmt.Errorf("grpc: dial %s: %w", sockPath, err)
	}

	client := &GRPCClient{
		cmd:     cmd,
		conn:    conn,
		sockDir: sockDir,
	}
	// Warm up connection and verify RPC round-trip.
	if _, err := client.Spin(ctx, 0); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("grpc: warm-up Spin(0): %w", err)
	}
	return client, nil
}

// Spin invokes the remote Spin RPC over the persistent Unix domain socket.
func (c *GRPCClient) Spin(ctx context.Context, iters uint64) (uint64, error) {
	req := &wrapperspb.UInt64Value{Value: iters}
	resp := new(wrapperspb.UInt64Value)
	if err := c.conn.Invoke(ctx, SpinServiceMethod, req, resp); err != nil {
		return 0, err
	}
	return resp.Value, nil
}

// Close tears down the gRPC connection and stops the sidecar process.
func (c *GRPCClient) Close() error {
	if c == nil {
		return nil
	}
	var err error
	if c.conn != nil {
		err = c.conn.Close()
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	}
	if c.sockDir != "" {
		_ = os.RemoveAll(c.sockDir)
	}
	return err
}
