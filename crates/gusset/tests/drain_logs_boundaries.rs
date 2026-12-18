//! `gusset_drain_logs` must hand back whole lines, never half a character.
//!
//! `append_line` truncates on a char boundary "so the ring never hands Go a
//! partial UTF-8 sequence", but the drain copied `min(len, buffered)` bytes
//! and cut wherever that landed: mid-line whenever the caller's buffer was
//! smaller than the backlog, and mid-character whenever the cut fell inside a
//! multi-byte sequence. A host that decodes each drained chunk as text (the
//! natural reading of `DrainLogs(buf) int`) logged U+FFFD garbage and split
//! diagnostics across two records.
//!
//! Separate binary: the log ring is process-global.

#![allow(unsafe_code)]

use gusset::ffi::{log_event, LOG_FRAME_HEADER_LEN, LOG_FRAME_MAGIC, LOG_FRAME_VERSION};

mod props;

use props::{drain_everything, drain_real as drain};

fn decode_messages(bytes: &[u8]) -> Vec<String> {
    let mut out = Vec::new();
    let mut pos = 0usize;
    while pos < bytes.len() {
        assert!(pos + LOG_FRAME_HEADER_LEN <= bytes.len());
        assert_eq!(bytes[pos], LOG_FRAME_MAGIC);
        assert_eq!(bytes[pos + 1], LOG_FRAME_VERSION);
        let len = u16::from_le_bytes([bytes[pos + 2], bytes[pos + 3]]) as usize;
        assert!(len >= LOG_FRAME_HEADER_LEN && pos + len <= bytes.len());
        let msg = std::str::from_utf8(&bytes[pos + LOG_FRAME_HEADER_LEN..pos + len])
            .unwrap_or_else(|e| panic!("binary frame message must be valid UTF-8: {e}"));
        out.push(msg.to_string());
        pos += len;
    }
    out
}

#[test]
fn drain_returns_whole_binary_frames_never_splitting() {
    drain_everything();

    // 3-byte characters: 30 bytes payload + 58-byte header = 88 bytes per frame.
    let first = "€".repeat(10);
    let second = "€".repeat(10);
    log_event(&first);
    log_event(&second);

    let frame_len = LOG_FRAME_HEADER_LEN + first.len();

    // A buffer smaller than the first frame returns 0 and leaves the frame intact.
    let tiny = drain(frame_len - 1);
    assert!(
        tiny.is_empty(),
        "drain must never split a binary frame when cap < frame_len"
    );

    // Room for the first frame plus part of the second: returns exactly the first frame.
    let chunk = drain(frame_len + 15);
    assert_eq!(chunk.len(), frame_len);
    assert_eq!(decode_messages(&chunk), vec![first]);

    // Remaining frame drains whole.
    let rest = drain(1 << 16);
    assert_eq!(rest.len(), frame_len);
    assert_eq!(decode_messages(&rest), vec![second]);
}
