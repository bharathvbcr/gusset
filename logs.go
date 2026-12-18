package gusset

import (
	"encoding/binary"
	"encoding/hex"
	"strconv"
)

// Binary log record frame wire constants. Must match crates/gusset/src/ffi/mod.rs
// (verified by tests/rust/constants_match.rs).
const (
	logFrameMagic     = 0x47 // 'G'
	logFrameVersion   = 0x01
	logFrameHeaderLen = 58
	logFrameMaxLen    = 65535
)

// LogLevel is the severity level encoded in a binary log record emitted by Rust.
type LogLevel uint8

const (
	// LogLevelDebug indicates verbose diagnostic output.
	LogLevelDebug LogLevel = 1
	// LogLevelInfo indicates informational runtime events.
	LogLevelInfo LogLevel = 2
	// LogLevelWarn indicates recoverable runtime warnings.
	LogLevelWarn LogLevel = 3
	// LogLevelError indicates runtime errors such as panics or completion write failures.
	LogLevelError LogLevel = 4
)

// String returns the canonical lowercase name of the log level.
func (l LogLevel) String() string {
	switch l {
	case LogLevelDebug:
		return "debug"
	case LogLevelInfo:
		return "info"
	case LogLevelWarn:
		return "warn"
	case LogLevelError:
		return "error"
	default:
		return "unknown"
	}
}

// Binary log record flags (bitmask in LogRecord.Flags).
const (
	// LogFlagHasTrace is set when TraceID or SpanID is non-zero.
	LogFlagHasTrace uint8 = 1 << 0
	// LogFlagTruncated is set when the UTF-8 message was truncated to fit the frame limit.
	LogFlagTruncated uint8 = 1 << 1
)

// LogRecord is a decoded diagnostic record from the Rust log ring.
//
// Message aliases the caller-provided buffer passed to [DrainLogRecords] or
// [DecodeLogFrames] so decoding allocates zero bytes per record. Callers that
// need to retain Message past the visit callback must copy it.
type LogRecord struct {
	TimestampNS uint64
	Level       LogLevel
	Flags       uint8
	Opcode      uint32
	HandleID    uint64
	Ticket      uint64
	TraceID     [16]byte
	SpanID      [8]byte
	Message     []byte
}

// HasTrace reports whether the record carries a non-zero trace or span ID.
func (r LogRecord) HasTrace() bool {
	return r.Flags&LogFlagHasTrace != 0
}

// Truncated reports whether the record's message was truncated to fit the frame limit.
func (r LogRecord) Truncated() bool {
	return r.Flags&LogFlagTruncated != 0
}

// DrainLogRecords drains raw binary frames from the Rust log ring into buf and
// invokes visit for each decoded [LogRecord] without allocating per record.
//
// It returns the number of decoded records. Call repeatedly with the same
// scratch buffer until it returns 0 to empty the ring.
func DrainLogRecords(buf []byte, visit func(LogRecord)) int {
	n := DrainLogs(buf)
	if n == 0 {
		return 0
	}
	return DecodeLogFrames(buf[:n], visit)
}

// DecodeLogFrames decodes compact binary log frames from data and invokes visit
// for each complete valid frame without allocating per record.
//
// Decoding stops cleanly at the first truncated or malformed frame (wrong
// magic/version, length smaller than the header, or length exceeding the
// remaining bytes). It returns the number of decoded records.
func DecodeLogFrames(data []byte, visit func(LogRecord)) int {
	count := 0
	pos := 0
	for pos+logFrameHeaderLen <= len(data) {
		if data[pos] != logFrameMagic || data[pos+1] != logFrameVersion {
			break
		}
		frameLen := int(binary.LittleEndian.Uint16(data[pos+2 : pos+4]))
		if frameLen < logFrameHeaderLen || pos+frameLen > len(data) {
			break
		}
		var rec LogRecord
		rec.TimestampNS = binary.LittleEndian.Uint64(data[pos+4 : pos+12])
		rec.Level = LogLevel(data[pos+12])
		rec.Flags = data[pos+13]
		rec.Opcode = binary.LittleEndian.Uint32(data[pos+14 : pos+18])
		rec.HandleID = binary.LittleEndian.Uint64(data[pos+18 : pos+26])
		rec.Ticket = binary.LittleEndian.Uint64(data[pos+26 : pos+34])
		copy(rec.TraceID[:], data[pos+34:pos+50])
		copy(rec.SpanID[:], data[pos+50:pos+58])
		rec.Message = data[pos+logFrameHeaderLen : pos+frameLen]
		count++
		if visit != nil {
			visit(rec)
		}
		pos += frameLen
	}
	return count
}

// FormatLogRecord appends a human-readable single-line representation of rec to
// dst and returns the extended slice.
func FormatLogRecord(dst []byte, rec LogRecord) []byte {
	dst = append(dst, "level="...)
	dst = append(dst, rec.Level.String()...)
	dst = append(dst, " ts="...)
	dst = strconv.AppendUint(dst, rec.TimestampNS, 10)
	if rec.HandleID != 0 {
		dst = append(dst, " handle="...)
		dst = strconv.AppendUint(dst, rec.HandleID, 10)
	}
	if rec.Ticket != 0 {
		dst = append(dst, " ticket="...)
		dst = strconv.AppendUint(dst, rec.Ticket, 10)
	}
	if rec.Opcode != 0 {
		dst = append(dst, " opcode="...)
		dst = strconv.AppendUint(dst, uint64(rec.Opcode), 10)
	}
	if rec.HasTrace() {
		var tidHex [32]byte
		var sidHex [16]byte
		hex.Encode(tidHex[:], rec.TraceID[:])
		hex.Encode(sidHex[:], rec.SpanID[:])
		dst = append(dst, " trace_id="...)
		dst = append(dst, tidHex[:]...)
		dst = append(dst, " span_id="...)
		dst = append(dst, sidHex[:]...)
	}
	dst = append(dst, " msg="...)
	dst = append(dst, rec.Message...)
	return dst
}
