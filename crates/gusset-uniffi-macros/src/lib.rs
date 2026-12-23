//! Zero-dependency pass-through UniFFI attribute and derive macros.
//!
//! Allows Rust domain crates to annotate functions, records, errors, and
//! callback interfaces with `#[uniffi::export]`, `#[uniffi::export(callback_interface)]`,
//! `#[derive(uniffi::Record)]`, and `#[derive(uniffi::Error)]` while
//! `tools/uniffi-bindgen-go --transport gusset` generates both the Go client
//! bindings and the Rust Gusset scaffolding with zero external crate dependencies.

extern crate proc_macro;

use proc_macro::TokenStream;

/// Marks a Rust function, streaming function, or callback interface trait for
/// UniFFI Gusset binding generation.
#[proc_macro_attribute]
pub fn export(_attr: TokenStream, item: TokenStream) -> TokenStream {
    item
}

/// Marks a Rust struct as a UniFFI record type for Gusset binding generation.
#[proc_macro_derive(Record)]
pub fn derive_record(_item: TokenStream) -> TokenStream {
    TokenStream::new()
}

/// Marks a Rust enum or struct as a UniFFI error type for Gusset binding generation.
#[proc_macro_derive(Error)]
pub fn derive_error(_item: TokenStream) -> TokenStream {
    TokenStream::new()
}

/// Marks a Rust enum as a UniFFI enum type for Gusset binding generation.
#[proc_macro_derive(Enum)]
pub fn derive_enum(_item: TokenStream) -> TokenStream {
    TokenStream::new()
}
