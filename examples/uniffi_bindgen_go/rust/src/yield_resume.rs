//! Yield-resume streaming, foreign callback interface, and panic-on-resume
//! continuations demonstrating non-blocking Rust workers over Gusset.

use crate::scaffolding_gen::{
    IFACE_ID_HOSTCALLBACK, METHOD_ID_HOSTCALLBACK_ON_CALL, STATUS_SUCCESS, read_string, write_i32,
    write_string, write_u8,
};
use gusset_core::alloc::{count_buffer_alloc, count_buffer_dealloc};
use gusset_core::{Continuation, JobContext, JobOutput, TurnOutput};

/// Retained byte buffer accounted in `gusset_alloc_stats` so mid-stream
/// cancellation and handle-poison tests can verify deterministic release.
struct TrackedScratch(Vec<u8>);

impl TrackedScratch {
    fn new(len: usize) -> Self {
        if len > 0 {
            count_buffer_alloc(len);
        }
        Self(vec![0xAB; len])
    }
}

impl Drop for TrackedScratch {
    fn drop(&mut self) {
        if !self.0.is_empty() {
            count_buffer_dealloc(self.0.len());
        }
    }
}

#[uniffi::export(callback_interface)]
pub trait HostCallback {
    fn on_call(&self, key: String, seq: i32) -> Result<String, String>;
}

struct ByteStreamCont {
    remaining: usize,
    chunk_size: usize,
    offset: usize,
    _scratch: TrackedScratch,
}

impl ByteStreamCont {
    fn next_turn(mut self) -> TurnOutput {
        if self.remaining == 0 {
            return TurnOutput::Final(JobOutput::Bytes(Vec::new()));
        }
        let n = self.remaining.min(self.chunk_size);
        let mut chunk = vec![0u8; n];
        for (i, b) in chunk.iter_mut().enumerate() {
            *b = ((self.offset + i) & 0xFF) as u8;
        }
        self.remaining -= n;
        self.offset += n;
        if self.remaining == 0 {
            TurnOutput::Chunk {
                bytes: chunk,
                next: Box::new(DoneCont),
            }
        } else {
            TurnOutput::Chunk {
                bytes: chunk,
                next: Box::new(self),
            }
        }
    }
}

impl Continuation for ByteStreamCont {
    fn resume(self: Box<Self>, ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
        ctx.check()?;
        Ok((*self).next_turn())
    }
}

struct DoneCont;
impl Continuation for DoneCont {
    fn resume(self: Box<Self>, _ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
        Ok(TurnOutput::Final(JobOutput::Bytes(Vec::new())))
    }
}

#[uniffi::export(streaming)]
pub fn stream_bytes(total_bytes: i32, chunk_size: i32) -> Result<TurnOutput, String> {
    if total_bytes < 0 || chunk_size <= 0 {
        return Err("invalid stream_bytes parameters".to_string());
    }
    let cont = ByteStreamCont {
        remaining: total_bytes as usize,
        chunk_size: chunk_size as usize,
        offset: 0,
        _scratch: TrackedScratch::new(0),
    };
    Ok(cont.next_turn())
}

#[uniffi::export(streaming)]
pub fn stream_with_retained_state(
    total_bytes: i32,
    chunk_size: i32,
    retained_bytes: i32,
) -> Result<TurnOutput, String> {
    if total_bytes < 0 || chunk_size <= 0 || retained_bytes < 0 {
        return Err("invalid stream_with_retained_state parameters".to_string());
    }
    let cont = ByteStreamCont {
        remaining: total_bytes as usize,
        chunk_size: chunk_size as usize,
        offset: 0,
        _scratch: TrackedScratch::new(retained_bytes as usize),
    };
    Ok(cont.next_turn())
}

#[uniffi::export(framed, returns = "Vec<u8>")]
pub fn single_shot_bytes(total_bytes: i32) -> Result<TurnOutput, String> {
    if total_bytes < 0 {
        return Err("invalid single_shot_bytes parameter".to_string());
    }
    let n = total_bytes as usize;
    let mut data = vec![0u8; n];
    for (i, b) in data.iter_mut().enumerate() {
        *b = (i & 0xFF) as u8;
    }
    Ok(TurnOutput::Final(JobOutput::Bytes(data)))
}

struct CallbackLoopCont {
    key: String,
    remaining: i32,
    seq: i32,
    last_reply: String,
}

impl CallbackLoopCont {
    fn make_host_call(self) -> TurnOutput {
        let mut args = Vec::with_capacity(self.key.len() + 8);
        write_string(&mut args, &self.key);
        write_i32(&mut args, self.seq);
        TurnOutput::HostCall {
            iface_id: IFACE_ID_HOSTCALLBACK,
            method_id: METHOD_ID_HOSTCALLBACK_ON_CALL,
            args,
            next: Box::new(self),
        }
    }
}

impl Continuation for CallbackLoopCont {
    fn resume(
        mut self: Box<Self>,
        ctx: &JobContext,
        mut input: &[u8],
    ) -> Result<TurnOutput, String> {
        ctx.check()?;
        self.last_reply = read_string(&mut input)?;
        self.remaining -= 1;
        self.seq += 1;
        if self.remaining <= 0 {
            let mut out = Vec::with_capacity(self.last_reply.len() + 8);
            write_u8(&mut out, STATUS_SUCCESS);
            write_string(&mut out, &self.last_reply);
            return Ok(TurnOutput::Final(JobOutput::Bytes(out)));
        }
        Ok((*self).make_host_call())
    }
}

#[uniffi::export(framed, returns = "String")]
pub fn invoke_host_callbacks(key: String, count: i32) -> Result<TurnOutput, String> {
    if count <= 0 {
        let mut out = Vec::with_capacity(8);
        write_u8(&mut out, STATUS_SUCCESS);
        write_string(&mut out, "");
        return Ok(TurnOutput::Final(JobOutput::Bytes(out)));
    }
    let cont = CallbackLoopCont {
        key,
        remaining: count,
        seq: 0,
        last_reply: String::new(),
    };
    Ok(cont.make_host_call())
}

struct PanicOnResumeCont;
impl Continuation for PanicOnResumeCont {
    fn resume(self: Box<Self>, _ctx: &JobContext, _input: &[u8]) -> Result<TurnOutput, String> {
        panic!("uniffi engine: deliberate panic on resumed continuation turn");
    }
}

#[uniffi::export(streaming)]
pub fn panic_on_resume() -> Result<TurnOutput, String> {
    Ok(TurnOutput::Chunk {
        bytes: b"first-chunk".to_vec(),
        next: Box::new(PanicOnResumeCont),
    })
}
