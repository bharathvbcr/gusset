module altbench

go 1.27.5

// Benchmark-only module for comparing cgo-free alternatives (wazero, purego)
// against pure Go on the same rs_spin loop. Kept separate from the root module
// so root go.mod stays zero-dependency and `go test ./...` / `make build` do
// not require wasm32-unknown-unknown or external packages.

require (
	github.com/ebitengine/purego v0.11.3
	github.com/tetratelabs/wazero v1.12.0
)

require golang.org/x/sys v0.44.0 // indirect
