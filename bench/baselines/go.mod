module github.com/bharathvbcr/gusset/bench/baselines

go 1.27.5

// Isolated benchmark module for ecosystem transport baselines (PureGo, RawCgo,
// SemCgo, Gusset, IsolateIPC, PuregoFFI, WasmWazero, GrpcSidecar). Third-party
// runtime dependencies live strictly here so the root module and bench/seed/go
// stay free of benchmark-only dependencies.
require (
	github.com/bharathvbcr/gusset v0.0.0
	github.com/ebitengine/purego v0.8.4
	github.com/tetratelabs/wazero v1.9.0
	google.golang.org/grpc v1.71.1
)

require (
	golang.org/x/net v0.34.0 // indirect
	golang.org/x/sys v0.29.0 // indirect
	golang.org/x/text v0.21.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20250115164207-1a7da9e5054f // indirect
	google.golang.org/protobuf v1.36.4 // indirect
)

replace github.com/bharathvbcr/gusset => ../..
