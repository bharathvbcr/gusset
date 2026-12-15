//! Scoped context wrapper bridging Gusset's [`JobContext`] into UniFFI handlers (I3, R9).
//!
//! No `thread_local!` state is used (R7): handlers opt into cooperative
//! cancellation by accepting `&DispatchContext<'_>` or `&JobContext` explicitly.

use gusset::JobContext;

/// Scoped dispatch context passed to context-aware UniFFI entry points.
///
/// Wraps [`gusset::JobContext`] without thread-local storage (R7), letting
/// long-running UniFFI operations call `ctx.check()?` between work units to
/// honor Go `context.Context` deadlines and cancellation (I3, R9).
#[derive(Debug)]
pub struct DispatchContext<'a> {
    job: &'a JobContext,
}

impl<'a> DispatchContext<'a> {
    /// Creates a new scoped dispatch context wrapping a Gusset [`JobContext`].
    #[inline]
    pub const fn new(job: &'a JobContext) -> Self {
        Self { job }
    }

    /// Returns the underlying Gusset [`JobContext`].
    #[inline]
    pub const fn job_context(&self) -> &'a JobContext {
        self.job
    }

    /// Checks whether the job has been cancelled or exceeded its deadline (I3, R9).
    ///
    /// Returns `Err(String)` formatted with Gusset's canonical cancellation text
    /// when cancelled or timed out, which Go maps to `context.Canceled` or
    /// `context.DeadlineExceeded`.
    #[inline]
    pub fn check(&self) -> Result<(), String> {
        self.job.check().map_err(String::from)
    }
}
