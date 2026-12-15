module transportbench

go 1.27

require (
	// Isolated benchmark-only module comparing Go-to-Rust transports (Gusset,
	// raw cgo, purego, wazero, and persistent Unix-domain socket IPC) on
	// byte-identical Rust work. Third-party dependencies live here so the root
	// gusset module adds zero dependencies.
	github.com/bharathvbcr/gusset v0.0.0
	github.com/ebitengine/purego v0.11.3
	github.com/tetratelabs/wazero v1.12.0
)

require golang.org/x/sys v0.44.0 // indirect

replace github.com/bharathvbcr/gusset => ../..
