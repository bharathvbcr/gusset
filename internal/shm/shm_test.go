//go:build unix

package shm

import (
	"bytes"
	"syscall"
	"testing"
	"unsafe"
)

func TestCreateAttachAndTwoPartyUnmap(t *testing.T) {
	fd, seg1, err := Create(1 << 20)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if seg1.Cap() < 1<<20 {
		t.Fatalf("Cap = %d, want >= %d", seg1.Cap(), 1<<20)
	}
	if uintptr(unsafe.Pointer(unsafe.SliceData(seg1.Data())))%64 != 0 {
		t.Fatalf("segment is not 64-byte aligned")
	}

	// Write pattern from creator side.
	copy(seg1.Data()[:11], "hello-shm!!")

	// Attach same fd in-process to verify shared mapping.
	dupFD, err := syscall.Dup(fd)
	if err != nil {
		_ = syscall.Close(fd)
		_ = seg1.UnmapImmediate()
		t.Fatalf("Dup: %v", err)
	}
	_ = syscall.Close(fd)

	seg2, err := Attach(dupFD, seg1.Cap())
	if err != nil {
		_ = seg1.UnmapImmediate()
		t.Fatalf("Attach: %v", err)
	}
	if !bytes.Equal(seg2.Data()[:11], []byte("hello-shm!!")) {
		t.Fatalf("attached data = %q, want %q", seg2.Data()[:11], "hello-shm!!")
	}

	// Two-party lifecycle on seg1: MarkWorkerDone alone must not unmap while host holds it.
	if err := seg1.MarkWorkerDone(); err != nil {
		t.Fatalf("MarkWorkerDone: %v", err)
	}
	seg1.mu.Lock()
	unmapped := seg1.unmapped
	seg1.mu.Unlock()
	if unmapped {
		t.Fatal("seg1 unmapped before ReleaseHost")
	}
	if !bytes.Equal(seg1.Data()[:11], []byte("hello-shm!!")) {
		t.Fatal("seg1 data unreadable before ReleaseHost")
	}
	if err := seg1.ReleaseHost(); err != nil {
		t.Fatalf("ReleaseHost: %v", err)
	}
	seg1.mu.Lock()
	unmapped = seg1.unmapped
	seg1.mu.Unlock()
	if !unmapped {
		t.Fatal("seg1 not unmapped after both MarkWorkerDone and ReleaseHost")
	}

	// Idempotent second release.
	if err := seg1.ReleaseHost(); err != nil {
		t.Fatalf("second ReleaseHost: %v", err)
	}
	if err := seg2.UnmapImmediate(); err != nil {
		t.Fatalf("seg2 UnmapImmediate: %v", err)
	}
}

func TestSocketpairSendRecvFD(t *testing.T) {
	c1, f2, err := Socketpair()
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer func() { _ = c1.Close() }()
	// Dup f2's fd before WrapUnixFD because WrapUnixFD closes the fd it wraps.
	dup2, err := syscall.Dup(int(f2.Fd()))
	if err != nil {
		_ = f2.Close()
		t.Fatalf("Dup: %v", err)
	}
	_ = f2.Close()
	c2, err := WrapUnixFD(dup2, "test-ctrl-child")
	if err != nil {
		t.Fatalf("WrapUnixFD: %v", err)
	}
	defer func() { _ = c2.Close() }()

	fd, seg, err := Create(4096)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = seg.UnmapImmediate() }()
	copy(seg.Data()[:8], []byte{1, 2, 3, 4, 5, 6, 7, 8})

	msg := []byte("ctrl-frame-payload-32-bytes-0000")
	if err := SendMsg(c1, msg, fd); err != nil {
		_ = syscall.Close(fd)
		t.Fatalf("SendMsg: %v", err)
	}
	_ = syscall.Close(fd)

	buf := make([]byte, len(msg))
	rfd, err := RecvMsg(c2, buf)
	if err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if !bytes.Equal(buf, msg) {
		t.Fatalf("RecvMsg payload = %q, want %q", buf, msg)
	}
	if rfd < 0 {
		t.Fatalf("RecvMsg fd = %d, want >= 0", rfd)
	}
	seg2, err := Attach(rfd, seg.Cap())
	if err != nil {
		t.Fatalf("Attach received fd: %v", err)
	}
	defer func() { _ = seg2.UnmapImmediate() }()
	if !bytes.Equal(seg2.Data()[:8], []byte{1, 2, 3, 4, 5, 6, 7, 8}) {
		t.Fatalf("received shm bytes = %v, want [1..8]", seg2.Data()[:8])
	}
}
