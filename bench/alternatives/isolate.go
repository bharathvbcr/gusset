package alternatives

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/bharathvbcr/gusset/internal/isolate"
)

// DefaultIsolateWorkerPath returns the path to the compiled isolateworker binary.
func DefaultIsolateWorkerPath() string {
	if p := os.Getenv("FFIBENCH_ISOLATE_WORKER"); p != "" {
		return p
	}
	return filepath.Join("bin", "isolateworker")
}

// IsolateClient wraps an out-of-process internal/isolate.Proc worker running
// Gusset's diagnostic mode 11 over JSON-framed pipes.
type IsolateClient struct {
	proc *isolate.Proc
}

// StartIsolate launches the isolateworker binary with poolSize workers.
func StartIsolate(ctx context.Context, workerPath string, poolSize int) (*IsolateClient, error) {
	if workerPath == "" {
		workerPath = DefaultIsolateWorkerPath()
	}
	absWorker, err := filepath.Abs(workerPath)
	if err != nil {
		return nil, fmt.Errorf("isolate: resolve worker %q: %w", workerPath, err)
	}
	if _, err := os.Stat(absWorker); err != nil {
		return nil, fmt.Errorf("isolate: worker binary %q not found (build with `go build -o bin/isolateworker ./cmd/isolateworker`): %w", absWorker, err)
	}
	cmd := exec.Command(absWorker, "-pool", strconv.Itoa(poolSize))
	cmd.Stderr = os.Stderr
	proc, err := isolate.Start(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("isolate: start worker: %w", err)
	}
	return &IsolateClient{proc: proc}, nil
}

// Spin sends a diagnostic mode 11 payload over the JSON pipe and decodes the
// 8-byte little-endian uint64 checksum returned by the worker.
func (c *IsolateClient) Spin(ctx context.Context, payload []byte) (uint64, error) {
	out, err := c.proc.Call(ctx, payload)
	if err != nil {
		return 0, err
	}
	if len(out) != 8 {
		return 0, fmt.Errorf("isolate: unexpected spin response length %d, want 8", len(out))
	}
	return binary.LittleEndian.Uint64(out), nil
}

// Close closes the isolate worker process.
func (c *IsolateClient) Close() error {
	if c == nil || c.proc == nil {
		return nil
	}
	return c.proc.Close()
}
