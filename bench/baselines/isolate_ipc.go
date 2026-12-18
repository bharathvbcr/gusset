package baselines

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/bharathvbcr/gusset"
)

// Faithful mirror of internal/isolate's length-prefixed JSON pipe transport
// (requests on worker stdin, responses on an extra protocol pipe fd 3) so
// bench/baselines can benchmark out-of-process Gusset IPC without importing
// Gusset's internal package.

const (
	isolateWorkerEnv     = "GUSSET_BASELINES_ISOLATE_WORKER"
	isolatePoolSizeEnv   = "GUSSET_BASELINES_ISOLATE_POOL"
	isolateProtocolFDEnv = "GUSSET_BASELINES_ISOLATE_FD"
)

type isolateReq struct {
	Op string `json:"op"`
	ID uint64 `json:"id,omitempty"`
	In []byte `json:"in,omitempty"`
}

type isolateResp struct {
	Op  string `json:"op,omitempty"`
	ID  uint64 `json:"id,omitempty"`
	Out []byte `json:"out,omitempty"`
	Err string `json:"err,omitempty"`
}

func writeIsolateFrame(w io.Writer, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(payload)
	return err
}

func readIsolateFrame(r io.Reader, v any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return err
	}
	return json.Unmarshal(buf, v)
}

// runIsolateWorker runs inside the re-exec'd child process when
// GUSSET_BASELINES_ISOLATE_WORKER=1 is set.
func runIsolateWorker() int {
	poolSz := 4
	if v := os.Getenv(isolatePoolSizeEnv); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			poolSz = n
		}
	}
	fd, err := strconv.Atoi(os.Getenv(isolateProtocolFDEnv))
	if err != nil || fd < 3 {
		fmt.Fprintf(os.Stderr, "isolate worker: invalid fd %q\n", os.Getenv(isolateProtocolFDEnv))
		return 2
	}
	protoOut := os.NewFile(uintptr(fd), "isolate-proto")
	defer protoOut.Close()

	h, err := gusset.Open(gusset.WithPoolSize(poolSz), gusset.WithDiagnosticEngine())
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate worker: gusset.Open: %v\n", err)
		return 1
	}
	defer h.Close()

	var wmu sync.Mutex
	send := func(resp *isolateResp) error {
		wmu.Lock()
		defer wmu.Unlock()
		return writeIsolateFrame(protoOut, resp)
	}
	if err := send(&isolateResp{Op: "hello"}); err != nil {
		return 1
	}

	br := bufio.NewReader(os.Stdin)
	var wg sync.WaitGroup
	for {
		var req isolateReq
		if err := readIsolateFrame(br, &req); err != nil {
			wg.Wait()
			if errors.Is(err, io.EOF) {
				return 0
			}
			return 1
		}
		if req.Op != "submit" {
			continue
		}
		wg.Add(1)
		go func(r isolateReq) {
			defer wg.Done()
			out, callErr := h.Call(context.Background(), r.In)
			resp := &isolateResp{ID: r.ID, Out: out}
			if callErr != nil {
				resp.Err = callErr.Error()
			}
			_ = send(resp)
		}(req)
	}
}

type isolateResult struct {
	out []byte
	err error
}

type isolateProc struct {
	cmd     *exec.Cmd
	stdin   *os.File
	rd      *os.File
	sem     chan struct{}
	writeMu sync.Mutex
	nextID  atomic.Uint64

	mu      sync.Mutex
	waiters map[uint64]chan isolateResult
	closed  bool
	done    chan struct{}
}

func openIsolateProc(poolSz int) (*isolateProc, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	rd, wr, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		isolateWorkerEnv+"=1",
		fmt.Sprintf("%s=%d", isolatePoolSizeEnv, poolSz),
		isolateProtocolFDEnv+"=3",
	)
	cmd.ExtraFiles = []*os.File{wr}
	cmd.Stderr = os.Stderr
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		_ = rd.Close()
		_ = wr.Close()
		return nil, err
	}
	stdinFile, ok := stdinPipe.(*os.File)
	if !ok {
		_ = rd.Close()
		_ = wr.Close()
		return nil, fmt.Errorf("isolate: stdin pipe is not *os.File")
	}

	if err := cmd.Start(); err != nil {
		_ = rd.Close()
		_ = wr.Close()
		return nil, err
	}
	_ = wr.Close()

	br := bufio.NewReader(rd)
	var hello isolateResp
	if err := readIsolateFrame(br, &hello); err != nil || hello.Op != "hello" {
		_ = stdinFile.Close()
		_ = rd.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("isolate: bad hello frame: %v", err)
	}

	p := &isolateProc{
		cmd:     cmd,
		stdin:   stdinFile,
		rd:      rd,
		sem:     make(chan struct{}, poolSz),
		waiters: make(map[uint64]chan isolateResult),
		done:    make(chan struct{}),
	}
	go p.readLoop(br)
	return p, nil
}

func (p *isolateProc) readLoop(br *bufio.Reader) {
	defer close(p.done)
	for {
		var resp isolateResp
		if err := readIsolateFrame(br, &resp); err != nil {
			p.mu.Lock()
			p.closed = true
			for id, ch := range p.waiters {
				ch <- isolateResult{err: err}
				delete(p.waiters, id)
			}
			p.mu.Unlock()
			return
		}
		p.mu.Lock()
		ch := p.waiters[resp.ID]
		delete(p.waiters, resp.ID)
		p.mu.Unlock()
		if ch != nil {
			var callErr error
			if resp.Err != "" {
				callErr = errors.New(resp.Err)
			}
			ch <- isolateResult{out: resp.Out, err: callErr}
		}
	}
}

func (p *isolateProc) Call(ctx context.Context, payload []byte) ([]byte, error) {
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-p.sem }()

	id := p.nextID.Add(1)
	ch := make(chan isolateResult, 1)

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errors.New("isolate: closed")
	}
	p.waiters[id] = ch
	p.mu.Unlock()

	p.writeMu.Lock()
	err := writeIsolateFrame(p.stdin, &isolateReq{Op: "submit", ID: id, In: payload})
	p.writeMu.Unlock()
	if err != nil {
		p.mu.Lock()
		delete(p.waiters, id)
		p.mu.Unlock()
		return nil, err
	}

	select {
	case res := <-ch:
		return res.out, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *isolateProc) Close() error {
	_ = p.stdin.Close()
	<-p.done
	_ = p.rd.Close()
	return p.cmd.Wait()
}
