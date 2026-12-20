module github.com/bharathvbcr/gusset/bench/alternatives

go 1.27.5

// Isolated benchmark module for alternative Go-to-Rust boundary baselines.
// Keeps purego, wazero, grpc, and protobuf out of the root module's go.mod
// and bench/seed/go/go.mod.
require (
	github.com/bharathvbcr/gusset v0.0.0
	github.com/ebitengine/purego v0.9.1
	github.com/tetratelabs/wazero v1.9.0
	google.golang.org/grpc v1.73.0
	google.golang.org/protobuf v1.36.6
)

require (
	golang.org/x/net v0.38.0 // indirect
	golang.org/x/sys v0.31.0 // indirect
	golang.org/x/text v0.23.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20250324211829-b45e905df463 // indirect
)

replace github.com/bharathvbcr/gusset => ../..
