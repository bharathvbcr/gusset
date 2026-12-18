package isolate

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestWriteFrame_ExactLimitAndOversized(t *testing.T) {
	val := request{Op: opSubmit, ID: 7}
	raw, err := json.Marshal(val)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	exactLimit := len(raw)

	// Exact limit must succeed and omit json.Encoder's trailing newline.
	var wire bytes.Buffer
	if err := writeFrame(&wire, val, exactLimit); err != nil {
		t.Fatalf("writeFrame at exact limit (%d): %v", exactLimit, err)
	}
	b := wire.Bytes()
	if len(b) != 4+exactLimit {
		t.Fatalf("wire length = %d, want %d", len(b), 4+exactLimit)
	}
	if gotLen := int(binary.BigEndian.Uint32(b[:4])); gotLen != exactLimit {
		t.Fatalf("header length = %d, want %d", gotLen, exactLimit)
	}
	if !bytes.Equal(b[4:], raw) {
		t.Fatalf("wire body = %q, want %q", b[4:], raw)
	}

	// One byte below must fail without writing anything to the underlying writer.
	var rejected bytes.Buffer
	err = writeFrame(&rejected, val, exactLimit-1)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("writeFrame at limit-1 = %v, want limit exceeded error", err)
	}
	if rejected.Len() != 0 {
		t.Fatalf("rejected writeFrame wrote %d bytes, want 0", rejected.Len())
	}
}

func TestLimitedBuffer_RefusesBeforeAllocatingPastLimit(t *testing.T) {
	const limit = 32
	lb := limitedBuffer{limit: limit}

	// Oversized single write must be refused before growing lb.buf.
	oversized := bytes.Repeat([]byte("a"), 1<<20)
	if n, err := lb.Write(oversized); !errors.Is(err, errFrameLimitExceeded) || n != 0 {
		t.Fatalf("Write(1MiB) = (%d, %v), want (0, errFrameLimitExceeded)", n, err)
	}
	if lb.buf.Len() != 0 || lb.buf.Cap() != 0 {
		t.Fatalf("limitedBuffer allocated after refusing oversized write: len=%d cap=%d", lb.buf.Len(), lb.buf.Cap())
	}

	// Incremental writes up to limit+1 (for json.Encoder's trailing '\n') succeed;
	// one more byte is refused without growing past limit+1.
	chunk := bytes.Repeat([]byte("b"), 16)
	if _, err := lb.Write(chunk); err != nil {
		t.Fatalf("first chunk: %v", err)
	}
	if _, err := lb.Write(chunk); err != nil {
		t.Fatalf("second chunk: %v", err)
	}
	if _, err := lb.Write([]byte{'\n'}); err != nil {
		t.Fatalf("trailing newline: %v", err)
	}
	if _, err := lb.Write([]byte{'x'}); !errors.Is(err, errFrameLimitExceeded) {
		t.Fatalf("byte past limit+1 = %v, want errFrameLimitExceeded", err)
	}
	if lb.buf.Len() != limit+1 {
		t.Fatalf("len = %d, want %d", lb.buf.Len(), limit+1)
	}
}

// finalChunkErrReader returns the entire payload, delivering the final chunk
// with both n > 0 bytes and a non-nil error (permitted by io.Reader).
type finalChunkErrReader struct {
	data []byte
	err  error
	done bool
}

func (r *finalChunkErrReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		r.done = true
		return n, r.err
	}
	return n, nil
}

func TestReadFrame_FinalChunkErrorReturnsFrameError(t *testing.T) {
	// Payload must exceed the 16-byte bufio.Reader buffer after the first read so
	// bufio.Reader reads the final chunk directly from the underlying io.Reader
	// and surfaces (n, sentinel) to io.ReadAll with len(body) == int(length).
	payload, err := json.Marshal(request{Op: opSubmit, ID: 42, In: bytes.Repeat([]byte("x"), 48)})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	frame := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(payload)))
	copy(frame[4:], payload)

	sentinel := errors.New("pipe read failure on final chunk")
	r := bufio.NewReaderSize(&finalChunkErrReader{data: frame, err: sentinel}, 16)

	var got request
	err = readFrame(r, maxRequestFrame, &got)
	var fe *frameError
	if !errors.As(err, &fe) {
		t.Fatalf("readFrame = %v (%T), want *frameError", err, err)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("frameError wraps %v, want %v", fe.Unwrap(), sentinel)
	}
	if !bytes.Equal(fe.consumed, frame) {
		t.Fatalf("consumed = %d bytes, want full %d-byte frame", len(fe.consumed), len(frame))
	}
}

func TestReadFrame_FinalChunkEOFSucceeds(t *testing.T) {
	want := request{Op: opSubmit, ID: 99}
	payload, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	frame := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(payload)))
	copy(frame[4:], payload)

	r := bufio.NewReaderSize(&finalChunkErrReader{data: frame, err: io.EOF}, 16)
	var got request
	if err := readFrame(r, maxRequestFrame, &got); err != nil {
		t.Fatalf("readFrame with clean EOF on final chunk = %v, want nil", err)
	}
	if got.Op != want.Op || got.ID != want.ID {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
