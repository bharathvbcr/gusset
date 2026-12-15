//! Typed domain and engine error types for cross-boundary error propagation.

use crate::header::CancelReason;
use std::borrow::Cow;
use std::fmt;

/// A typed application-level error returned by an engine across the FFI boundary.
///
/// Unlike a runtime failure (`FFI_ERR`) or a caught panic (`FFI_PANIC`), a
/// `DomainError` crosses the boundary as `FFI_DOMAIN_ERR` without poisoning the
/// handle, and surfaces in Go as `*gusset.DomainError` for `errors.Is` and
/// `errors.As` matching.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DomainError {
    /// Application-defined numeric error code.
    pub code: u32,
    /// Optional symbolic kind tag (UTF-8), e.g. `"math.division_by_zero"`.
    pub kind: Cow<'static, str>,
    /// Human-readable error message (UTF-8).
    pub message: String,
    /// Optional opaque detail payload (may contain arbitrary bytes, including NUL).
    pub detail: Vec<u8>,
}

impl DomainError {
    /// Constructs a new `DomainError` with no detail bytes.
    pub fn new(code: u32, kind: impl Into<Cow<'static, str>>, message: impl Into<String>) -> Self {
        Self {
            code,
            kind: kind.into(),
            message: message.into(),
            detail: Vec::new(),
        }
    }

    /// Attaches opaque detail bytes to this `DomainError`.
    pub fn with_detail(mut self, detail: impl Into<Vec<u8>>) -> Self {
        self.detail = detail.into();
        self
    }

    /// Constructs a `DomainError` from any `std::error::Error` value.
    pub fn from_error<E: std::error::Error>(
        code: u32,
        kind: impl Into<Cow<'static, str>>,
        err: &E,
    ) -> Self {
        Self::new(code, kind, err.to_string())
    }
}

impl fmt::Display for DomainError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.kind.is_empty() {
            write!(f, "domain error [{}]: {}", self.code, self.message)
        } else {
            write!(
                f,
                "domain error [{} {}]: {}",
                self.code, self.kind, self.message
            )
        }
    }
}

impl std::error::Error for DomainError {}

/// Error returned by a typed engine handler.
///
/// Separates untyped runtime/transport failures (`FFI_ERR`) from typed
/// application domain errors (`FFI_DOMAIN_ERR`).
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum EngineError {
    /// An untyped runtime or transport error, reported across FFI as `FFI_ERR`.
    Runtime(String),
    /// A typed application domain error, reported across FFI as `FFI_DOMAIN_ERR`.
    Domain(DomainError),
}

impl EngineError {
    /// Constructs an untyped runtime error (`FFI_ERR`).
    pub fn runtime(message: impl Into<String>) -> Self {
        Self::Runtime(message.into())
    }

    /// Constructs a typed domain error (`FFI_DOMAIN_ERR`).
    pub fn domain(
        code: u32,
        kind: impl Into<Cow<'static, str>>,
        message: impl Into<String>,
    ) -> Self {
        Self::Domain(DomainError::new(code, kind, message))
    }

    /// Wraps any `std::error::Error` into an `EngineError::Runtime` using its
    /// `Display` representation (matching CXX `Result` ergonomics).
    pub fn from_error<E: std::error::Error>(err: E) -> Self {
        Self::Runtime(err.to_string())
    }
}

impl fmt::Display for EngineError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Runtime(msg) => f.write_str(msg),
            Self::Domain(dom) => fmt::Display::fmt(dom, f),
        }
    }
}

impl std::error::Error for EngineError {}

impl From<String> for EngineError {
    fn from(msg: String) -> Self {
        Self::Runtime(msg)
    }
}

impl From<&str> for EngineError {
    fn from(msg: &str) -> Self {
        Self::Runtime(msg.to_string())
    }
}

impl From<DomainError> for EngineError {
    fn from(err: DomainError) -> Self {
        Self::Domain(err)
    }
}

impl From<CancelReason> for EngineError {
    fn from(reason: CancelReason) -> Self {
        Self::Runtime(String::from(reason))
    }
}
