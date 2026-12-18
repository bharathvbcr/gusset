//! Local Rust gRPC server over a Unix domain socket for the `GrpcSidecar`
//! transport baseline in `bench/baselines`.
//!
//! Implements the unary RPC `/spin.SpinService/Spin` using standard HTTP/2
//! gRPC framing and standard protobuf wire encoding (via `tonic` + `prost`),
//! without requiring `protoc` at build time.
//!
//! Usage:
//!   grpc-spin-server <unix-socket-path>

#![allow(clippy::disallowed_methods)]

use std::convert::Infallible;
use std::future::Future;
use std::path::PathBuf;
use std::pin::Pin;
use std::task::{Context, Poll};

use http::{Request, Response};
use prost::Message;
use tokio::net::UnixListener;
use tokio_stream::wrappers::UnixListenerStream;
use tonic::body::BoxBody;
use tonic::codec::ProstCodec;
use tonic::server::{Grpc, NamedService, UnaryService};
use tonic::transport::Server;
use tonic::{Request as TonicRequest, Response as TonicResponse, Status};
use tower::Service;

/// Byte-identical to `bench/seed/rs/src/lib.rs` (`rs_spin`) and Gusset
/// diagnostic mode 11.
#[inline(never)]
fn rs_spin(iters: u64) -> u64 {
    let mut acc: u64 = 0;
    for i in 0..iters {
        acc = acc.wrapping_add(i.wrapping_mul(i) ^ acc.rotate_left(7));
    }
    std::hint::black_box(acc)
}

#[derive(Clone, PartialEq, Message)]
struct SpinRequest {
    #[prost(uint64, tag = "1")]
    iters: u64,
}

#[derive(Clone, PartialEq, Message)]
struct SpinResponse {
    #[prost(uint64, tag = "1")]
    acc: u64,
}

#[derive(Clone, Default)]
struct SpinUnary;

impl UnaryService<SpinRequest> for SpinUnary {
    type Response = SpinResponse;
    type Future =
        Pin<Box<dyn Future<Output = Result<TonicResponse<Self::Response>, Status>> + Send>>;

    fn call(&mut self, request: TonicRequest<SpinRequest>) -> Self::Future {
        let iters = request.into_inner().iters;
        Box::pin(async move {
            let acc = rs_spin(iters);
            Ok(TonicResponse::new(SpinResponse { acc }))
        })
    }
}

#[derive(Clone, Default)]
struct SpinGrpcService;

impl NamedService for SpinGrpcService {
    const NAME: &'static str = "spin.SpinService";
}

impl Service<Request<BoxBody>> for SpinGrpcService {
    type Response = Response<BoxBody>;
    type Error = Infallible;
    type Future = Pin<Box<dyn Future<Output = Result<Self::Response, Self::Error>> + Send>>;

    fn poll_ready(&mut self, _cx: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, req: Request<BoxBody>) -> Self::Future {
        match req.uri().path() {
            "/spin.SpinService/Spin" => {
                let fut = async move {
                    let codec = ProstCodec::<SpinResponse, SpinRequest>::default();
                    let mut grpc = Grpc::new(codec);
                    let res = grpc.unary(SpinUnary, req).await;
                    Ok(res)
                };
                Box::pin(fut)
            }
            _ => Box::pin(async move {
                Ok(Response::builder()
                    .status(200)
                    .header("grpc-status", "12")
                    .header("content-type", "application/grpc")
                    .body(tonic::body::empty_body())
                    .unwrap_or_else(|_| Response::new(tonic::body::empty_body())))
            }),
        }
    }
}

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    let sock_path: PathBuf = match std::env::args_os().nth(1) {
        Some(p) => PathBuf::from(p),
        None => {
            eprintln!("usage: grpc-spin-server <unix-socket-path>");
            std::process::exit(2);
        }
    };

    if sock_path.exists() {
        let _ = std::fs::remove_file(&sock_path);
    }

    let listener = UnixListener::bind(&sock_path)?;
    let incoming = UnixListenerStream::new(listener);

    // Signal readiness to the parent benchmark harness on stdout.
    println!("READY");

    Server::builder()
        .add_service(SpinGrpcService)
        .serve_with_incoming_shutdown(incoming, async {
            let _ = tokio::signal::ctrl_c().await;
        })
        .await?;

    let _ = std::fs::remove_file(&sock_path);
    Ok(())
}
