//! Pull-based cursor streaming and host-callback turns over `Handle.CallBuffer` (R5).
//!
//! Streaming runs entirely over existing `gusset_submit` and `gusset_take`
//! calls without adding a single C ABI export or calling back into Go from
//! Rust worker threads. Each turn carries a 16-byte little-endian header:
//!
//! - bytes `0..8`:  `session_id: u64` (`0` on `TURN_OPEN`; assigned by Rust)
//! - bytes `8..12`: `turn_kind: u32`
//! - bytes `12..16`: `seq: u32` (monotonically increasing per session, starting at 0)
//!
//! Sessions are scoped to the [`Handle`](super::Handle) that opened them:
//! [`MAX_SESSIONS_PER_HANDLE`] bounds active sessions per handle, and
//! `Handle::close`, `Handle::poison`, `Drop`, or an explicit `TURN_CLOSE`
//! releases all Rust session state immediately.

use super::engine::{engine_opcode, register_engine};
use super::{lock_recover, IdMap, JobOutput};
use crate::alloc::BufferAlloc;
use crate::header::JobContext;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};

/// Byte length of the little-endian session turn header (`session_id`, `turn_kind`, `seq`).
pub const SESSION_HEADER_LEN: usize = 16;

/// Request turn kind: open a new streaming session with the initial payload.
pub const TURN_OPEN: u32 = 1;
/// Request turn kind: pull the next output chunk or host-callback request.
pub const TURN_NEXT: u32 = 2;
/// Request turn kind: deliver a host-callback response and pull the next step.
pub const TURN_HOST_RESP: u32 = 3;
/// Request turn kind: close/abort the session and drop its Rust state immediately.
pub const TURN_CLOSE: u32 = 4;

/// Response turn kind: session opened cleanly; `session_id` is in the header.
pub const TURN_OPEN_ACK: u32 = 9;
/// Response turn kind: data chunk payload follows the 16-byte header.
pub const TURN_CHUNK: u32 = 10;
/// Response turn kind: Rust requests a host callback with the payload after the header.
pub const TURN_HOST_CALL: u32 = 11;
/// Response turn kind: stream completed cleanly; session state has been dropped.
pub const TURN_DONE: u32 = 12;

/// Maximum number of concurrent open streaming sessions permitted per handle.
pub const MAX_SESSIONS_PER_HANDLE: usize = 64;

/// Global monotonically increasing session id counter (starts at 1; 0 means new session).
static NEXT_SESSION_ID: AtomicU64 = AtomicU64::new(1);

/// A chunk buffer backed by [`BufferAlloc`] with 16 bytes reserved at the front
/// for the session turn header.
///
/// Writing page bytes directly into a `StreamBuffer` lets Gusset adopt the
/// allocation as a zero-copy `JobOutput::Allocated` buffer without copying
/// the page or allocating a second `Vec<u8>`.
#[derive(Debug)]
pub struct StreamBuffer {
    inner: Vec<u8, BufferAlloc>,
}

impl StreamBuffer {
    /// Allocates a `StreamBuffer` with capacity for `payload_capacity` payload bytes
    /// plus the 16-byte session header.
    pub fn with_capacity(payload_capacity: usize) -> Result<Self, String> {
        let total = SESSION_HEADER_LEN
            .checked_add(payload_capacity)
            .ok_or_else(|| "gusset: stream buffer capacity overflow".to_string())?;
        let mut inner: Vec<u8, BufferAlloc> = Vec::new_in(BufferAlloc);
        inner.try_reserve_exact(total).map_err(|e| e.to_string())?;
        inner.resize(SESSION_HEADER_LEN, 0);
        Ok(Self { inner })
    }

    /// Appends payload bytes to the buffer using fallible reservation.
    pub fn try_extend_from_slice(&mut self, bytes: &[u8]) -> Result<(), String> {
        self.inner
            .try_reserve(bytes.len())
            .map_err(|e| e.to_string())?;
        self.inner.extend_from_slice(bytes);
        Ok(())
    }

    /// Returns the payload length (excluding the 16-byte session header).
    pub fn len(&self) -> usize {
        self.inner.len().saturating_sub(SESSION_HEADER_LEN)
    }

    /// Reports whether the payload is empty.
    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    fn into_job_output(mut self, session_id: u64, turn_kind: u32, seq: u32) -> JobOutput {
        write_header(
            &mut self.inner[..SESSION_HEADER_LEN],
            session_id,
            turn_kind,
            seq,
        );
        JobOutput::Allocated(self.inner)
    }
}

/// One turn's output from a pull-based [`StreamSession`].
#[derive(Debug)]
pub enum StreamStep {
    /// Emit a data chunk; the session stays open for subsequent pull turns.
    Chunk(Vec<u8>),
    /// Emit a zero-copy data chunk built in [`StreamBuffer`] (`BufferAlloc` memory).
    ChunkBuf(StreamBuffer),
    /// Request a host callback from Go; Go invokes its `HostHandler` and sends
    /// the reply on the next turn via [`StreamSession::on_host_response`].
    HostCall(Vec<u8>),
    /// Complete the stream cleanly (with optional final payload bytes). The
    /// runtime drops the session immediately after this turn.
    Done(Vec<u8>),
}

/// Stateful per-session cursor driven one pull turn at a time on Gusset workers.
pub trait StreamSession: Send + 'static {
    /// Produces the next chunk, host-callback request, or completion.
    fn next(&mut self, ctx: &JobContext) -> Result<StreamStep, String>;

    /// Delivers the host's response to a prior [`StreamStep::HostCall`] and
    /// produces the next step.
    fn on_host_response(
        &mut self,
        ctx: &JobContext,
        response: &[u8],
    ) -> Result<StreamStep, String> {
        let _ = (ctx, response);
        Err("gusset: stream session does not accept host responses".to_string())
    }
}

/// Factory for pull-based streaming sessions (R5-safe: no callbacks into Go).
pub trait StreamEngine: Send + Sync + 'static {
    /// Session state created per `Handle.OpenSession`.
    type Session: StreamSession;

    /// Opens a new session from the initial request payload.
    fn open(&self, ctx: &JobContext, input: &[u8]) -> Result<Self::Session, String>;
}

struct SessionEntry {
    session: Box<dyn StreamSession>,
    expected_seq: u32,
    awaiting_host_resp: bool,
    opcode: u32,
}

#[derive(Default)]
struct HandleSessions {
    /// Live idle sessions waiting for their next pull turn.
    sessions: IdMap<u64, SessionEntry>,
    /// Count of sessions currently checked out by an in-flight worker turn.
    checked_out: usize,
}

impl HandleSessions {
    fn total_active(&self) -> usize {
        self.sessions.len() + self.checked_out
    }
}

/// Per-handle session registry keyed by `Handle::handle_id`.
///
/// A session is removed from the map before its `next` / `on_host_response`
/// runs and re-inserted only if it continues. That guarantees:
/// - No lock is held while user code runs (zero blocking contention across workers).
/// - A panic in `next` / `on_host_response` drops the session during unwind
///   without poisoning the table.
/// - `drop_handle_sessions(handle_id)` deterministically drops every idle
///   session on `Handle::close`, `Handle::poison`, or `Drop`.
static HANDLE_SESSIONS: Mutex<Option<IdMap<u64, HandleSessions>>> = Mutex::new(None);

/// Drops all streaming sessions associated with `handle_id`.
///
/// Called on `Handle::close`, `Handle::poison`, and `Drop for Handle`.
pub(crate) fn drop_handle_sessions(handle_id: u64) {
    let removed = {
        let mut guard = lock_recover(&HANDLE_SESSIONS);
        guard.as_mut().and_then(|map| map.remove(&handle_id))
    };
    // Drop outside the global lock so session destructors never run under it.
    drop(removed);
}

/// Returns the number of active streaming sessions on `handle_id` (test helper).
#[cfg(test)]
pub(crate) fn active_session_count(handle_id: u64) -> usize {
    let guard = lock_recover(&HANDLE_SESSIONS);
    guard
        .as_ref()
        .and_then(|m| m.get(&handle_id))
        .map(HandleSessions::total_active)
        .unwrap_or(0)
}

fn read_header(input: &[u8]) -> Result<(u64, u32, u32, &[u8]), String> {
    if input.len() < SESSION_HEADER_LEN {
        return Err(format!(
            "gusset: stream payload too short ({} bytes, need at least {SESSION_HEADER_LEN})",
            input.len()
        ));
    }
    let session_id = u64::from_le_bytes([
        input[0], input[1], input[2], input[3], input[4], input[5], input[6], input[7],
    ]);
    let turn_kind = u32::from_le_bytes([input[8], input[9], input[10], input[11]]);
    let seq = u32::from_le_bytes([input[12], input[13], input[14], input[15]]);
    Ok((session_id, turn_kind, seq, &input[SESSION_HEADER_LEN..]))
}

fn write_header(dst: &mut [u8], session_id: u64, turn_kind: u32, seq: u32) {
    dst[0..8].copy_from_slice(&session_id.to_le_bytes());
    dst[8..12].copy_from_slice(&turn_kind.to_le_bytes());
    dst[12..16].copy_from_slice(&seq.to_le_bytes());
}

fn encode_frame_allocated(
    session_id: u64,
    turn_kind: u32,
    seq: u32,
    payload: &[u8],
) -> Result<JobOutput, String> {
    let mut buf = StreamBuffer::with_capacity(payload.len())?;
    buf.try_extend_from_slice(payload)?;
    Ok(buf.into_job_output(session_id, turn_kind, seq))
}

fn encode_header_only(session_id: u64, turn_kind: u32, seq: u32) -> JobOutput {
    let mut out = vec![0u8; SESSION_HEADER_LEN];
    write_header(&mut out, session_id, turn_kind, seq);
    JobOutput::Bytes(out)
}

/// Guard that decrements `checked_out` if a checked-out session unwinds or exits
/// without being re-inserted.
struct CheckoutGuard {
    handle_id: u64,
    active: bool,
}

impl CheckoutGuard {
    fn new(handle_id: u64) -> Self {
        Self {
            handle_id,
            active: true,
        }
    }

    fn finish_and_reinsert(mut self, session_id: u64, entry: SessionEntry) {
        self.active = false;
        let mut guard = lock_recover(&HANDLE_SESSIONS);
        if let Some(hs) = guard.as_mut().and_then(|m| m.get_mut(&self.handle_id)) {
            hs.checked_out = hs.checked_out.saturating_sub(1);
            hs.sessions.insert(session_id, entry);
        }
        // If handle_id was already dropped (Handle::close/poison raced), `entry`
        // is dropped here outside the map.
    }
}

impl Drop for CheckoutGuard {
    fn drop(&mut self) {
        if self.active {
            let mut guard = lock_recover(&HANDLE_SESSIONS);
            if let Some(hs) = guard.as_mut().and_then(|m| m.get_mut(&self.handle_id)) {
                hs.checked_out = hs.checked_out.saturating_sub(1);
                if hs.sessions.is_empty() && hs.checked_out == 0 {
                    if let Some(map) = guard.as_mut() {
                        map.remove(&self.handle_id);
                    }
                }
            }
        }
    }
}

fn dispatch_stream<E: StreamEngine>(
    engine: &E,
    ctx: &JobContext,
    input: &[u8],
) -> Result<JobOutput, String> {
    let (session_id, turn_kind, seq, payload) = read_header(input)?;
    let handle_id = ctx.handle_id();
    let opcode = ctx.opcode();

    match turn_kind {
        TURN_OPEN => {
            if session_id != 0 || seq != 0 {
                return Err(format!(
                    "gusset: TURN_OPEN requires session_id=0 and seq=0 (got session_id={session_id}, seq={seq})"
                ));
            }
            // Reserve capacity before creating the session so we never exceed
            // MAX_SESSIONS_PER_HANDLE even under concurrent opens.
            {
                let mut guard = lock_recover(&HANDLE_SESSIONS);
                let map = guard.get_or_insert_with(IdMap::default);
                let hs = map.entry(handle_id).or_default();
                if hs.total_active() >= MAX_SESSIONS_PER_HANDLE {
                    return Err(format!(
                        "gusset: handle reached maximum of {MAX_SESSIONS_PER_HANDLE} active streaming sessions"
                    ));
                }
                hs.checked_out += 1;
            }
            let checkout = CheckoutGuard::new(handle_id);
            let session = engine.open(ctx, payload)?;
            let new_id = NEXT_SESSION_ID.fetch_add(1, Ordering::Relaxed);
            let entry = SessionEntry {
                session: Box::new(session),
                expected_seq: 1,
                awaiting_host_resp: false,
                opcode,
            };
            checkout.finish_and_reinsert(new_id, entry);
            Ok(encode_header_only(new_id, TURN_OPEN_ACK, 0))
        }

        TURN_NEXT | TURN_HOST_RESP => {
            if session_id == 0 {
                return Err("gusset: stream turn requires nonzero session_id".to_string());
            }
            let mut entry = {
                let mut guard = lock_recover(&HANDLE_SESSIONS);
                let hs = guard
                    .as_mut()
                    .and_then(|m| m.get_mut(&handle_id))
                    .ok_or_else(|| format!("gusset: unknown stream session {session_id}"))?;
                let entry = hs.sessions.remove(&session_id).ok_or_else(|| {
                    format!("gusset: unknown or busy stream session {session_id}")
                })?;
                hs.checked_out += 1;
                entry
            };
            let checkout = CheckoutGuard::new(handle_id);

            if entry.opcode != opcode {
                return Err(format!(
                    "gusset: stream session {session_id} belongs to opcode {}, not {opcode}",
                    entry.opcode
                ));
            }
            if seq != entry.expected_seq {
                return Err(format!(
                    "gusset: stream session {session_id} expected seq {}, got {seq}",
                    entry.expected_seq
                ));
            }
            let step = match (turn_kind, entry.awaiting_host_resp) {
                (TURN_NEXT, false) => entry.session.next(ctx)?,
                (TURN_HOST_RESP, true) => entry.session.on_host_response(ctx, payload)?,
                (TURN_NEXT, true) => {
                    return Err(format!(
                        "gusset: stream session {session_id} is awaiting a host response (TURN_HOST_RESP)"
                    ));
                }
                (TURN_HOST_RESP, false) => {
                    return Err(format!(
                        "gusset: stream session {session_id} did not request a host callback"
                    ));
                }
                _ => unreachable!(),
            };

            entry.expected_seq = entry.expected_seq.wrapping_add(1);
            match step {
                StreamStep::Chunk(data) => {
                    entry.awaiting_host_resp = false;
                    let out = encode_frame_allocated(session_id, TURN_CHUNK, seq, &data)?;
                    drop(data);
                    checkout.finish_and_reinsert(session_id, entry);
                    Ok(out)
                }
                StreamStep::ChunkBuf(buf) => {
                    entry.awaiting_host_resp = false;
                    let out = buf.into_job_output(session_id, TURN_CHUNK, seq);
                    checkout.finish_and_reinsert(session_id, entry);
                    Ok(out)
                }
                StreamStep::HostCall(req) => {
                    entry.awaiting_host_resp = true;
                    let out = encode_frame_allocated(session_id, TURN_HOST_CALL, seq, &req)?;
                    drop(req);
                    checkout.finish_and_reinsert(session_id, entry);
                    Ok(out)
                }
                StreamStep::Done(final_data) => {
                    // Drop session immediately (checkout guard drops without reinserting).
                    drop(entry);
                    if final_data.is_empty() {
                        Ok(encode_header_only(session_id, TURN_DONE, seq))
                    } else {
                        encode_frame_allocated(session_id, TURN_DONE, seq, &final_data)
                    }
                }
            }
        }

        TURN_CLOSE => {
            if session_id != 0 {
                let removed = {
                    let mut guard = lock_recover(&HANDLE_SESSIONS);
                    let removed = guard
                        .as_mut()
                        .and_then(|m| m.get_mut(&handle_id))
                        .and_then(|hs| hs.sessions.remove(&session_id));
                    if let Some(map) = guard.as_mut() {
                        if let Some(hs) = map.get(&handle_id) {
                            if hs.sessions.is_empty() && hs.checked_out == 0 {
                                map.remove(&handle_id);
                            }
                        }
                    }
                    removed
                };
                drop(removed);
            }
            Ok(encode_header_only(session_id, TURN_DONE, seq))
        }

        other => Err(format!("gusset: unknown stream turn kind {other}")),
    }
}

/// Registers a [`StreamEngine`] under a specific nonzero `opcode`.
pub fn register_stream_engine<E: StreamEngine>(opcode: u32, engine: E) -> Result<(), String> {
    let engine = Arc::new(engine);
    register_engine(opcode, move |ctx, input| {
        dispatch_stream(&*engine, ctx, input)
    })
}

/// Registers a [`StreamEngine`] under the deterministic nonzero opcode derived
/// from `name` via [`engine_opcode`], returning that opcode.
pub fn register_stream_engine_named<E: StreamEngine>(name: &str, engine: E) -> Result<u32, String> {
    if name.is_empty() {
        return Err("gusset: engine name must not be empty".to_string());
    }
    let opcode = engine_opcode(name);
    register_stream_engine(opcode, engine)?;
    Ok(opcode)
}

/// Wraps a [`StreamEngine`] into a plain handler closure suitable for
/// [`crate::export_engines!`] or [`register_engine`].
pub fn stream_engine_handler<E: StreamEngine>(
    engine: E,
) -> impl Fn(&JobContext, &[u8]) -> Result<JobOutput, String> + Send + Sync + 'static {
    let engine = Arc::new(engine);
    move |ctx, input| dispatch_stream(&*engine, ctx, input)
}

#[cfg(test)]
#[allow(clippy::disallowed_methods)]
mod tests {
    use super::*;
    use crate::header::CallHeader;
    use std::sync::atomic::AtomicBool;

    struct PagedStream {
        remaining: usize,
        page_size: usize,
        offset: usize,
        host_turns_left: usize,
        host_acc: u64,
    }

    impl StreamSession for PagedStream {
        fn next(&mut self, ctx: &JobContext) -> Result<StreamStep, String> {
            ctx.check()?;
            if self.host_turns_left > 0 {
                self.host_turns_left -= 1;
                return Ok(StreamStep::HostCall(self.host_acc.to_le_bytes().to_vec()));
            }
            if self.remaining == 0 {
                return Ok(StreamStep::Done(self.host_acc.to_le_bytes().to_vec()));
            }
            let n = self.remaining.min(self.page_size);
            let mut buf = StreamBuffer::with_capacity(n)?;
            let mut page = Vec::new();
            page.try_reserve_exact(n).map_err(|e| e.to_string())?;
            for i in 0..n {
                page.push(((self.offset + i) & 0xff) as u8);
            }
            buf.try_extend_from_slice(&page)?;
            self.offset += n;
            self.remaining -= n;
            Ok(StreamStep::ChunkBuf(buf))
        }

        fn on_host_response(
            &mut self,
            ctx: &JobContext,
            response: &[u8],
        ) -> Result<StreamStep, String> {
            ctx.check()?;
            if response.len() == 8 {
                let v = u64::from_le_bytes([
                    response[0],
                    response[1],
                    response[2],
                    response[3],
                    response[4],
                    response[5],
                    response[6],
                    response[7],
                ]);
                self.host_acc = self.host_acc.wrapping_add(v);
            }
            self.next(ctx)
        }
    }

    struct PagedEngine;

    impl StreamEngine for PagedEngine {
        type Session = PagedStream;

        fn open(&self, _ctx: &JobContext, input: &[u8]) -> Result<Self::Session, String> {
            if input.len() < 12 {
                return Err("need total_bytes(u32), page_size(u32), host_turns(u32)".to_string());
            }
            let remaining = u32::from_le_bytes([input[0], input[1], input[2], input[3]]) as usize;
            let page_size = u32::from_le_bytes([input[4], input[5], input[6], input[7]]) as usize;
            let host_turns_left =
                u32::from_le_bytes([input[8], input[9], input[10], input[11]]) as usize;
            Ok(PagedStream {
                remaining,
                page_size: page_size.max(1),
                offset: 0,
                host_turns_left,
                host_acc: 0,
            })
        }
    }

    fn make_req(session_id: u64, turn_kind: u32, seq: u32, payload: &[u8]) -> Vec<u8> {
        let mut out = vec![0u8; SESSION_HEADER_LEN + payload.len()];
        write_header(&mut out[..SESSION_HEADER_LEN], session_id, turn_kind, seq);
        out[SESSION_HEADER_LEN..].copy_from_slice(payload);
        out
    }

    fn output_bytes(out: JobOutput) -> Vec<u8> {
        match out {
            JobOutput::Bytes(v) => v,
            JobOutput::Allocated(v) => v.to_vec(),
            JobOutput::Buffer(_) => panic!("unexpected Buffer variant in unit test"),
        }
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn stream_1mib_in_64kib_pages_and_host_callbacks() {
        let handle_id = 900_001;
        let ctx = JobContext::new(
            CallHeader {
                reserved: 77,
                ..Default::default()
            },
            Arc::new(AtomicBool::new(false)),
        )
        .with_handle_id(handle_id);

        let mut init = Vec::new();
        init.extend_from_slice(&(1024u32 * 1024).to_le_bytes());
        init.extend_from_slice(&(64u32 * 1024).to_le_bytes());
        init.extend_from_slice(&5u32.to_le_bytes());

        let open_resp = output_bytes(
            dispatch_stream(&PagedEngine, &ctx, &make_req(0, TURN_OPEN, 0, &init)).expect("open"),
        );
        let (sid, kind, seq, _) = read_header(&open_resp).expect("header");
        assert_ne!(sid, 0);
        assert_eq!(kind, TURN_OPEN_ACK);
        assert_eq!(seq, 0);
        assert_eq!(active_session_count(handle_id), 1);

        let mut next_seq = 1u32;
        let mut received = 0usize;
        let mut host_calls = 0usize;
        let mut req = make_req(sid, TURN_NEXT, next_seq, &[]);
        loop {
            let resp = output_bytes(dispatch_stream(&PagedEngine, &ctx, &req).expect("turn"));
            let (rsid, rkind, rseq, body) = read_header(&resp).expect("resp header");
            assert_eq!(rsid, sid);
            assert_eq!(rseq, next_seq);
            next_seq += 1;
            match rkind {
                TURN_HOST_CALL => {
                    host_calls += 1;
                    req = make_req(sid, TURN_HOST_RESP, next_seq, &1u64.to_le_bytes());
                }
                TURN_CHUNK => {
                    assert_eq!(body.len(), 64 * 1024);
                    received += body.len();
                    req = make_req(sid, TURN_NEXT, next_seq, &[]);
                }
                TURN_DONE => {
                    assert_eq!(body, 5u64.to_le_bytes());
                    break;
                }
                other => panic!("unexpected turn kind {other}"),
            }
        }
        assert_eq!(host_calls, 5);
        assert_eq!(received, 1024 * 1024);
        assert_eq!(active_session_count(handle_id), 0);
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn enforces_max_sessions_per_handle_and_drops_on_handle_cleanup() {
        let handle_id = 900_002;
        let ctx = JobContext::new(
            CallHeader {
                reserved: 78,
                ..Default::default()
            },
            Arc::new(AtomicBool::new(false)),
        )
        .with_handle_id(handle_id);

        let mut init = Vec::new();
        init.extend_from_slice(&1024u32.to_le_bytes());
        init.extend_from_slice(&64u32.to_le_bytes());
        init.extend_from_slice(&0u32.to_le_bytes());
        let open_req = make_req(0, TURN_OPEN, 0, &init);

        for _ in 0..MAX_SESSIONS_PER_HANDLE {
            let res = dispatch_stream(&PagedEngine, &ctx, &open_req);
            assert!(res.is_ok());
        }
        assert_eq!(active_session_count(handle_id), MAX_SESSIONS_PER_HANDLE);

        let overflow = dispatch_stream(&PagedEngine, &ctx, &open_req);
        assert!(overflow.is_err());

        drop_handle_sessions(handle_id);
        assert_eq!(active_session_count(handle_id), 0);
    }
}
