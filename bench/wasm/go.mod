module wasmbench

go 1.27.5

// Benchmark-only module. It depends on wazero, links libffibench.a for the
// raw-cgo baseline, and imports Gusset via a local replace, keeping all
// benchmark-only dependencies out of the main module's go.mod.
require (
	github.com/bharathvbcr/gusset v0.0.0
	github.com/tetratelabs/wazero v1.9.0
)

replace github.com/bharathvbcr/gusset => ../..
