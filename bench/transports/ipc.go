package transportbench

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// ipcPool manages a persistent Rust Unix-domain socket server process and a
// bounded pool of persistent connections to it.
type ipcPool struct {
	cmd   *exec.Cmd
	dir   string
	conns chan net.Conn
	all   []net.Conn
}

func newIPCPool(size int) (*ipcPool, error) {
	if size < 1 {
		size = 1
	}
	binPath, err := filepath.Abs(filepath.Join("rs", "target", "release", "transport-ipc-server"))
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "gusset-ipc-*")
	if err != nil {
		return nil, err
	}
	sockPath := filepath.Join(dir, "bench.sock")

	cmd := exec.Command(binPath, sockPath)
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("start %s: %w", binPath, err)
	}

	p := &ipcPool{
		cmd:   cmd,
		dir:   dir,
		conns: make(chan net.Conn, size),
		all:   make([]net.Conn, 0, size),
	}

	// Wait for the socket to become ready.
	var first net.Conn
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, derr := net.Dial("unix", sockPath)
		if derr == nil {
			first = c
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if first == nil {
		_ = p.Close()
		return nil, fmt.Errorf("timed out waiting for %s on %s", binPath, sockPath)
	}
	p.all = append(p.all, first)
	p.conns <- first

	for i := 1; i < size; i++ {
		c, err := net.Dial("unix", sockPath)
		if err != nil {
			_ = p.Close()
			return nil, fmt.Errorf("dial unix socket %d: %w", i, err)
		}
		p.all = append(p.all, c)
		p.conns <- c
	}
	return p, nil
}

func (p *ipcPool) Call(iters uint64) (uint64, error) {
	conn := <-p.conns
	defer func() { p.conns <- conn }()

	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], iters)
	if _, err := conn.Write(buf[:]); err != nil {
		return 0, err
	}
	if _, err := io.ReadFull(conn, buf[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(buf[:]), nil
}

func (p *ipcPool) Close() error {
	for _, c := range p.all {
		_ = c.Close()
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_, _ = p.cmd.Process.Wait()
	}
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
	return nil
}
