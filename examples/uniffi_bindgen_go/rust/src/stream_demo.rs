//! Pull-based cursor streaming demo engine exported via `gusset_core::export_engines!`.

use gusset_core::{BufferAlloc, JobContext, StreamBuffer, StreamEngine, StreamSession, StreamStep};

pub(crate) struct DemoStreamSession {
    remaining: usize,
    page_size: usize,
    offset: usize,
    host_turns_left: usize,
    host_acc: u64,
    panic_on_turn: u32,
    turns_run: u32,
    /// Owned `BufferAlloc` allocation held for the lifetime of the session so
    /// Go tests can observe `gusset.Stats().LiveBytes` dropping back to
    /// baseline on `Handle.Close`, context cancellation, or `ErrPanic`.
    _held: Vec<u8, BufferAlloc>,
}

impl StreamSession for DemoStreamSession {
    fn next(&mut self, ctx: &JobContext) -> Result<StreamStep, String> {
        ctx.check()?;
        self.turns_run += 1;
        if self.panic_on_turn != 0 && self.turns_run == self.panic_on_turn {
            panic!("stream_demo: deliberate panic on turn {}", self.turns_run);
        }
        if self.host_turns_left > 0 {
            self.host_turns_left -= 1;
            return Ok(StreamStep::HostCall(self.host_acc.to_le_bytes().to_vec()));
        }
        if self.remaining == 0 {
            return Ok(StreamStep::Done(self.host_acc.to_le_bytes().to_vec()));
        }
        let n = self.remaining.min(self.page_size);
        let mut buf = StreamBuffer::with_capacity(n)?;
        // Fill directly in small stack chunks to avoid allocating a second 64 KiB Vec.
        let mut chunk = [0u8; 4096];
        let mut written = 0usize;
        while written < n {
            let take = (n - written).min(chunk.len());
            for (i, b) in chunk[..take].iter_mut().enumerate() {
                *b = ((self.offset + written + i) & 0xff) as u8;
            }
            buf.try_extend_from_slice(&chunk[..take])?;
            written += take;
        }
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

pub(crate) struct DemoStreamEngine;

impl StreamEngine for DemoStreamEngine {
    type Session = DemoStreamSession;

    fn open(&self, _ctx: &JobContext, input: &[u8]) -> Result<Self::Session, String> {
        if input.len() < 20 {
            return Err(
                "stream_demo: need 20-byte config (total_bytes, page_size, host_turns, hold_bytes, panic_on_turn)"
                    .to_string(),
            );
        }
        let remaining = u32::from_le_bytes([input[0], input[1], input[2], input[3]]) as usize;
        let page_size = u32::from_le_bytes([input[4], input[5], input[6], input[7]]) as usize;
        let host_turns_left =
            u32::from_le_bytes([input[8], input[9], input[10], input[11]]) as usize;
        let hold_bytes = u32::from_le_bytes([input[12], input[13], input[14], input[15]]) as usize;
        let panic_on_turn = u32::from_le_bytes([input[16], input[17], input[18], input[19]]);

        let mut held: Vec<u8, BufferAlloc> = Vec::new_in(BufferAlloc);
        if hold_bytes > 0 {
            held.try_reserve_exact(hold_bytes)
                .map_err(|e| e.to_string())?;
            held.resize(hold_bytes, 0xA5);
        }

        Ok(DemoStreamSession {
            remaining,
            page_size: page_size.max(1),
            offset: 0,
            host_turns_left,
            host_acc: 0,
            panic_on_turn,
            turns_run: 0,
            _held: held,
        })
    }
}
