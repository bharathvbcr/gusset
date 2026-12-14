//! UniFFI big-endian wire codecs backed by Gusset's [`BufferAlloc`].
//!
//! Responses are encoded directly into `Vec<u8, gusset::BufferAlloc>` using
//! fallible `try_reserve` and returned via `JobOutput::from(out)` so large
//! payloads (> 4 KiB) avoid extra copies and OOM aborts (R3, R16).

use gusset::{BufferAlloc, JobOutput};

/// Wire status byte for a successful UniFFI call response.
pub const STATUS_SUCCESS: u8 = 0;

/// Wire status byte for a typed UniFFI domain error response.
pub const STATUS_ERROR: u8 = 1;

/// Big-endian binary reader matching UniFFI's `RustBuffer` wire format.
#[derive(Debug)]
pub struct BufferReader<'a> {
    input: &'a [u8],
}

impl<'a> BufferReader<'a> {
    /// Creates a reader over the given byte slice.
    #[inline]
    pub const fn new(input: &'a [u8]) -> Self {
        Self { input }
    }

    /// Returns the number of unread bytes remaining.
    #[inline]
    pub const fn remaining(&self) -> usize {
        self.input.len()
    }

    /// Reads a signed 8-bit integer.
    pub fn read_i8(&mut self) -> Result<i8, String> {
        Ok(self.read_u8()? as i8)
    }

    /// Reads an unsigned 8-bit integer.
    pub fn read_u8(&mut self) -> Result<u8, String> {
        let Some((&first, rest)) = self.input.split_first() else {
            return Err("underflow reading u8".to_string());
        };
        self.input = rest;
        Ok(first)
    }

    /// Reads a boolean (1 byte; non-zero is `true`).
    pub fn read_bool(&mut self) -> Result<bool, String> {
        Ok(self.read_u8()? != 0)
    }

    /// Reads a big-endian signed 16-bit integer.
    pub fn read_i16(&mut self) -> Result<i16, String> {
        let bytes = self.take_exact::<2>("i16")?;
        Ok(i16::from_be_bytes(bytes))
    }

    /// Reads a big-endian unsigned 16-bit integer.
    pub fn read_u16(&mut self) -> Result<u16, String> {
        let bytes = self.take_exact::<2>("u16")?;
        Ok(u16::from_be_bytes(bytes))
    }

    /// Reads a big-endian signed 32-bit integer.
    pub fn read_i32(&mut self) -> Result<i32, String> {
        let bytes = self.take_exact::<4>("i32")?;
        Ok(i32::from_be_bytes(bytes))
    }

    /// Reads a big-endian unsigned 32-bit integer.
    pub fn read_u32(&mut self) -> Result<u32, String> {
        let bytes = self.take_exact::<4>("u32")?;
        Ok(u32::from_be_bytes(bytes))
    }

    /// Reads a big-endian signed 64-bit integer.
    pub fn read_i64(&mut self) -> Result<i64, String> {
        let bytes = self.take_exact::<8>("i64")?;
        Ok(i64::from_be_bytes(bytes))
    }

    /// Reads a big-endian unsigned 64-bit integer.
    pub fn read_u64(&mut self) -> Result<u64, String> {
        let bytes = self.take_exact::<8>("u64")?;
        Ok(u64::from_be_bytes(bytes))
    }

    /// Reads a big-endian 32-bit IEEE float.
    pub fn read_f32(&mut self) -> Result<f32, String> {
        let bytes = self.take_exact::<4>("f32")?;
        Ok(f32::from_be_bytes(bytes))
    }

    /// Reads a big-endian 64-bit IEEE float.
    pub fn read_f64(&mut self) -> Result<f64, String> {
        let bytes = self.take_exact::<8>("f64")?;
        Ok(f64::from_be_bytes(bytes))
    }

    /// Reads a 4-byte big-endian length-prefixed UTF-8 string.
    ///
    /// Negative lengths are rejected as underflow, and invalid UTF-8 is rejected
    /// without `from_utf8_unchecked` (R3).
    pub fn read_string(&mut self) -> Result<String, String> {
        let raw_len = self.read_i32()?;
        let Ok(len) = usize::try_from(raw_len) else {
            return Err("underflow reading string bytes".to_string());
        };
        if self.input.len() < len {
            return Err("underflow reading string bytes".to_string());
        }
        let (slice, rest) = self.input.split_at(len);
        let s = std::str::from_utf8(slice)
            .map_err(|e| format!("invalid UTF-8 in string: {e}"))?
            .to_string();
        self.input = rest;
        Ok(s)
    }

    /// Reads a 4-byte big-endian length-prefixed byte slice.
    pub fn read_bytes(&mut self) -> Result<Vec<u8>, String> {
        let raw_len = self.read_i32()?;
        let Ok(len) = usize::try_from(raw_len) else {
            return Err("underflow reading bytes".to_string());
        };
        if self.input.len() < len {
            return Err("underflow reading bytes".to_string());
        }
        let (slice, rest) = self.input.split_at(len);
        let mut out = Vec::new();
        out.try_reserve_exact(len)
            .map_err(|e| format!("failed to allocate {len} bytes: {e}"))?;
        out.extend_from_slice(slice);
        self.input = rest;
        Ok(out)
    }

    fn take_exact<const N: usize>(&mut self, ty: &str) -> Result<[u8; N], String> {
        if self.input.len() < N {
            return Err(format!("underflow reading {ty}"));
        }
        let (head, rest) = self.input.split_at(N);
        let mut out = [0u8; N];
        out.copy_from_slice(head);
        self.input = rest;
        Ok(out)
    }
}

/// Big-endian binary writer backed by `Vec<u8, gusset::BufferAlloc>`.
///
/// Every growth goes through [`Vec::try_reserve`] so an out-of-memory condition
/// returns an `Err(String)` rather than aborting the host Go process.
/// Call [`BufferWriter::into_job_output`] to return `JobOutput::from(out)` with
/// zero extra copies on the worker or cgo thread.
#[derive(Debug)]
pub struct BufferWriter {
    buf: Vec<u8, BufferAlloc>,
}

impl Default for BufferWriter {
    fn default() -> Self {
        Self::new()
    }
}

impl BufferWriter {
    /// Creates an empty writer backed by [`BufferAlloc`].
    #[inline]
    pub fn new() -> Self {
        Self {
            buf: Vec::new_in(BufferAlloc),
        }
    }

    /// Creates a writer with at least `capacity` bytes reserved fallibly.
    pub fn with_capacity(capacity: usize) -> Result<Self, String> {
        let mut buf: Vec<u8, BufferAlloc> = Vec::new_in(BufferAlloc);
        buf.try_reserve(capacity)
            .map_err(|e| format!("buffer allocation failed ({capacity} bytes): {e}"))?;
        Ok(Self { buf })
    }

    /// Fallibly reserves capacity for at least `additional` more bytes.
    #[inline]
    pub fn try_reserve(&mut self, additional: usize) -> Result<(), String> {
        self.buf
            .try_reserve(additional)
            .map_err(|e| format!("buffer allocation failed (+{additional} bytes): {e}"))
    }

    /// Returns the number of bytes written so far.
    #[inline]
    pub fn len(&self) -> usize {
        self.buf.len()
    }

    /// Returns `true` if no bytes have been written.
    #[inline]
    pub fn is_empty(&self) -> bool {
        self.buf.is_empty()
    }

    /// Returns a read-only view of the written bytes.
    #[inline]
    pub fn as_slice(&self) -> &[u8] {
        self.buf.as_slice()
    }

    /// Writes a signed 8-bit integer.
    pub fn write_i8(&mut self, v: i8) -> Result<(), String> {
        self.write_u8(v as u8)
    }

    /// Writes an unsigned 8-bit integer.
    pub fn write_u8(&mut self, v: u8) -> Result<(), String> {
        self.try_reserve(1)?;
        self.buf.push(v);
        Ok(())
    }

    /// Writes a boolean (1 for `true`, 0 for `false`).
    pub fn write_bool(&mut self, v: bool) -> Result<(), String> {
        self.write_u8(u8::from(v))
    }

    /// Writes a big-endian signed 16-bit integer.
    pub fn write_i16(&mut self, v: i16) -> Result<(), String> {
        self.write_raw(&v.to_be_bytes())
    }

    /// Writes a big-endian unsigned 16-bit integer.
    pub fn write_u16(&mut self, v: u16) -> Result<(), String> {
        self.write_raw(&v.to_be_bytes())
    }

    /// Writes a big-endian signed 32-bit integer.
    pub fn write_i32(&mut self, v: i32) -> Result<(), String> {
        self.write_raw(&v.to_be_bytes())
    }

    /// Writes a big-endian unsigned 32-bit integer.
    pub fn write_u32(&mut self, v: u32) -> Result<(), String> {
        self.write_raw(&v.to_be_bytes())
    }

    /// Writes a big-endian signed 64-bit integer.
    pub fn write_i64(&mut self, v: i64) -> Result<(), String> {
        self.write_raw(&v.to_be_bytes())
    }

    /// Writes a big-endian unsigned 64-bit integer.
    pub fn write_u64(&mut self, v: u64) -> Result<(), String> {
        self.write_raw(&v.to_be_bytes())
    }

    /// Writes a big-endian 32-bit IEEE float.
    pub fn write_f32(&mut self, v: f32) -> Result<(), String> {
        self.write_raw(&v.to_be_bytes())
    }

    /// Writes a big-endian 64-bit IEEE float.
    pub fn write_f64(&mut self, v: f64) -> Result<(), String> {
        self.write_raw(&v.to_be_bytes())
    }

    /// Writes a 4-byte big-endian length-prefixed UTF-8 string.
    pub fn write_string(&mut self, s: &str) -> Result<(), String> {
        self.write_bytes(s.as_bytes())
    }

    /// Writes a 4-byte big-endian length-prefixed byte slice.
    pub fn write_bytes(&mut self, bytes: &[u8]) -> Result<(), String> {
        let len = i32::try_from(bytes.len())
            .map_err(|_| format!("byte length {} exceeds i32::MAX", bytes.len()))?;
        self.try_reserve(4 + bytes.len())?;
        self.buf.extend_from_slice(&len.to_be_bytes());
        self.buf.extend_from_slice(bytes);
        Ok(())
    }

    /// Writes the [`STATUS_SUCCESS`] header byte.
    pub fn write_status_ok(&mut self) -> Result<(), String> {
        self.write_u8(STATUS_SUCCESS)
    }

    /// Writes the [`STATUS_ERROR`] header byte.
    pub fn write_status_err(&mut self) -> Result<(), String> {
        self.write_u8(STATUS_ERROR)
    }

    /// Converts the writer into a [`JobOutput`] backed by [`BufferAlloc`].
    ///
    /// Small payloads (`<= 4096` bytes) use `JobOutput::Bytes` so Gusset's
    /// inline completion ring fast path can deliver them without a `BufferAlloc`
    /// adoption round-trip; larger payloads (`> 4096` bytes) are returned as
    /// `JobOutput::from(out)` (`JobOutput::Allocated`) with zero extra copies.
    pub fn into_job_output(self) -> JobOutput {
        if self.buf.len() <= 4096 {
            let mut small = Vec::new();
            if small.try_reserve_exact(self.buf.len()).is_ok() {
                small.extend_from_slice(&self.buf);
                return JobOutput::Bytes(small);
            }
        }
        JobOutput::from(self.buf)
    }

    /// Always returns the underlying `Vec<u8, BufferAlloc>` as `JobOutput::from(out)`.
    #[inline]
    pub fn into_allocated_output(self) -> JobOutput {
        JobOutput::from(self.buf)
    }

    fn write_raw(&mut self, bytes: &[u8]) -> Result<(), String> {
        self.try_reserve(bytes.len())?;
        self.buf.extend_from_slice(bytes);
        Ok(())
    }
}
