package baselines

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// spinMsg represents both SpinRequest { uint64 iters = 1; } and
// SpinResponse { uint64 acc = 1; } on the standard protobuf wire format.
type spinMsg struct {
	val uint64
}

// spinProtoCodec implements grpc.Codec using standard protobuf wire encoding
// for field 1 (varint uint64, tag 0x08), matching prost::Message in
// grpc-spin-server without requiring protoc at build time.
type spinProtoCodec struct{}

func (spinProtoCodec) Name() string { return "proto" }

func (spinProtoCodec) Marshal(v any) ([]byte, error) {
	m, ok := v.(*spinMsg)
	if !ok {
		return nil, fmt.Errorf("spinProtoCodec.Marshal: unexpected type %T", v)
	}
	if m.val == 0 {
		return nil, nil
	}
	var buf [1 + binary.MaxVarintLen64]byte
	buf[0] = 0x08 // field 1, wire type 0 (varint)
	n := binary.PutUvarint(buf[1:], m.val)
	return buf[:1+n], nil
}

func (spinProtoCodec) Unmarshal(data []byte, v any) error {
	m, ok := v.(*spinMsg)
	if !ok {
		return fmt.Errorf("spinProtoCodec.Unmarshal: unexpected type %T", v)
	}
	m.val = 0
	if len(data) == 0 {
		return nil
	}
	tag, n := binary.Uvarint(data)
	if n <= 0 || tag != 0x08 {
		return fmt.Errorf("spinProtoCodec.Unmarshal: unexpected tag 0x%x", tag)
	}
	val, k := binary.Uvarint(data[n:])
	if k <= 0 {
		return fmt.Errorf("spinProtoCodec.Unmarshal: invalid varint")
	}
	m.val = val
	return nil
}

type grpcSidecar struct {
	cmd      *exec.Cmd
	conn     *grpc.ClientConn
	tempDir  string
	sockPath string
}

func grpcServerBinPath() string {
	return filepath.Join("rs", "target", "release", "grpc-spin-server")
}

func openGrpcSidecar() (*grpcSidecar, error) {
	binPath, err := filepath.Abs(grpcServerBinPath())
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(binPath); err != nil {
		return nil, fmt.Errorf("stat %s: %w (run `make bench-baselines` to build grpc-spin-server)", binPath, err)
	}
	dir, err := os.MkdirTemp("", "gusset-grpc-sidecar-*")
	if err != nil {
		return nil, err
	}
	sockPath := filepath.Join(dir, "spin.sock")

	cmd := exec.Command(binPath, sockPath)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("start grpc-spin-server: %w", err)
	}

	readyCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) == "READY" {
				readyCh <- nil
				return
			}
		}
		if err := sc.Err(); err != nil {
			readyCh <- err
			return
		}
		readyCh <- fmt.Errorf("grpc-spin-server exited before READY")
	}()

	select {
	case err := <-readyCh:
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			_ = os.RemoveAll(dir)
			return nil, err
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("timed out waiting for grpc-spin-server READY")
	}

	conn, err := grpc.NewClient(
		"passthrough:///unix",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(spinProtoCodec{})),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
		}),
	)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("grpc.NewClient: %w", err)
	}

	return &grpcSidecar{
		cmd:      cmd,
		conn:     conn,
		tempDir:  dir,
		sockPath: sockPath,
	}, nil
}

func (g *grpcSidecar) Spin(ctx context.Context, iters uint64) (uint64, error) {
	req := spinMsg{val: iters}
	var resp spinMsg
	if err := g.conn.Invoke(ctx, "/spin.SpinService/Spin", &req, &resp); err != nil {
		return 0, err
	}
	return resp.val, nil
}

func (g *grpcSidecar) Close() error {
	var firstErr error
	if g.conn != nil {
		if err := g.conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if g.cmd != nil && g.cmd.Process != nil {
		_ = g.cmd.Process.Signal(os.Interrupt)
		done := make(chan error, 1)
		go func() { done <- g.cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = g.cmd.Process.Kill()
			<-done
		}
	}
	if g.tempDir != "" {
		_ = os.RemoveAll(g.tempDir)
	}
	return firstErr
}
