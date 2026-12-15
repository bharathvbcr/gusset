module ffibench

go 1.27

require (
	// Benchmark-only module. It links libffibench.a for the raw-cgo baseline and
	// imports Gusset for the other half of the same measurement, which is why it is
	// a module of its own: neither dependency belongs in the main module's build.
	github.com/bharathvbcr/gusset v0.0.0
	github.com/ebitengine/purego v0.11.3
	github.com/tetratelabs/wazero v1.12.0
	google.golang.org/grpc v1.86.0
)

require (
	golang.org/x/net v0.60.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260921155816-b14227669459 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace github.com/bharathvbcr/gusset => ../../..
