package gen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/contrib/uniffi-bindgen-go-gusset/gen"
	"github.com/bharathvbcr/gusset/contrib/uniffi-bindgen-go-gusset/udl"
)

const sampleUDL = `
namespace math_service {
    [Throws=MathError]
    CalculateResponse calculate(CalculateRequest req);

    TextTransformResponse transform_text(TextTransformRequest req);

    [GussetContext]
    SlowJobResponse execute_slow_job([DurationMillis] i32 delay);

    void trigger_panic();
};

enum MathOperation {
    "Add",
    "Subtract",
    "Multiply",
    "Divide",
    "Power",
    "Sqrt",
};

dictionary CalculateRequest {
    MathOperation op;
    f64 a;
    f64 b;
};

dictionary CalculateResponse {
    f64 result;
    i64 operations_total;
};

[Error]
enum MathError {
    "UnknownOp",
    "DivisionByZero",
    "NegativeRoot",
    "Overflow",
};

dictionary TextTransformRequest {
    string text;
    boolean to_uppercase;
    boolean reverse;
};

dictionary TextTransformResponse {
    string transformed;
    i32 length;
};

dictionary SlowJobRequest {
    i32 duration_millis;
};

dictionary SlowJobResponse {
    i64 elapsed_millis;
    string status;
};
`

func TestGenerate_MathServiceUDL(t *testing.T) {
	schema, err := udl.Parse(sampleUDL)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(schema.Functions) != 4 {
		t.Fatalf("got %d functions, want 4", len(schema.Functions))
	}
	if !schema.Functions[2].GussetContext || !schema.Functions[2].Params[0].DurationMillis {
		t.Fatalf("expected GussetContext and DurationMillis on execute_slow_job: %+v", schema.Functions[2])
	}

	files, err := gen.Generate(schema, gen.Options{
		PackageName:  "uniffi_bindgen_go",
		InitFn:       "init_uniffi_engine",
		ResetFn:      "reset_uniffi_engine",
		BuildTag:     "gusset_uniffi_engine",
		StaticLibDir: "/opt/gusset/lib",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	for _, name := range []string{"bindings.go", "client.go", "rustbuffer.go", "engine_link.go", "exports.txt"} {
		if _, ok := files[name]; !ok {
			t.Fatalf("missing generated file %s", name)
		}
	}

	link := string(files["engine_link.go"])
	for _, want := range []string{
		"//go:build gusset_uniffi_engine",
		"#cgo LDFLAGS: -L/opt/gusset/lib -lgusset",
		"#cgo noescape init_uniffi_engine",
		"#cgo nocallback init_uniffi_engine",
		"#cgo noescape reset_uniffi_engine",
		"#cgo nocallback reset_uniffi_engine",
		"func RegisterCompiledEngine(opcode uint32) error",
		"func ResetCompiledEngine() error",
	} {
		if !strings.Contains(link, want) {
			t.Errorf("engine_link.go missing %q", want)
		}
	}

	exports := string(files["exports.txt"])
	if !strings.Contains(exports, "init_uniffi_engine\n") || !strings.Contains(exports, "reset_uniffi_engine\n") {
		t.Errorf("exports.txt missing init/reset exports:\n%s", exports)
	}
}

func TestGenerate_ExternalTransportImport(t *testing.T) {
	schema, err := udl.Parse(sampleUDL)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	files, err := gen.Generate(schema, gen.Options{
		PackageName:     "myclient",
		TransportImport: "github.com/bharathvbcr/gusset/contrib/uniffi-transport",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, ok := files["rustbuffer.go"]; ok {
		t.Fatalf("rustbuffer.go should not be emitted when TransportImport is set")
	}
	client := string(files["client.go"])
	if !strings.Contains(client, `"github.com/bharathvbcr/gusset/contrib/uniffi-transport"`) {
		t.Errorf("client.go missing external transport import")
	}
}

func TestUpstreamPinsExist(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "upstream-pins.toml"))
	if err != nil {
		t.Fatalf("read upstream-pins.toml: %v", err)
	}
	text := string(raw)
	for _, want := range []string{"[upstream.uniffi]", "[upstream.uniffi_bindgen_go]", "tag = "} {
		if !strings.Contains(text, want) {
			t.Errorf("upstream-pins.toml missing %q", want)
		}
	}
}
