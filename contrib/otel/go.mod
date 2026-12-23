module github.com/bharathvbcr/gusset/contrib/otel

go 1.27.5

require (
	github.com/bharathvbcr/gusset v0.0.0
	go.opentelemetry.io/otel v1.48.0
	go.opentelemetry.io/otel/log v1.48.0
	go.opentelemetry.io/otel/trace v1.48.0
)

require github.com/cespare/xxhash/v2 v2.3.0 // indirect

replace github.com/bharathvbcr/gusset => ../..
