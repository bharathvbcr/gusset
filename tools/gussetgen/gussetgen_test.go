package main

import (
	"strings"
	"testing"
)

func TestParseAndGenerateService(t *testing.T) {
	const src = `
#[gusset_core::service(crate = gusset_core)]
pub mod math_svc {
    use gusset_core::JobContext;

    pub enum MathOp {
        Add,
        Divide,
    }

    pub struct CalcResp {
        pub result: f64,
        pub total: i64,
    }

    pub enum MathError {
        DivisionByZero(String),
        UnknownOp(String),
    }

    pub fn calculate(op: MathOp, a: f64, b: f64) -> Result<CalcResp, MathError> {
        let _ = (op, a, b);
        todo!()
    }

    pub fn slow(ctx: &JobContext, delay_ms: i32) -> Result<String, String> {
        let _ = (ctx, delay_ms);
        todo!()
    }
}
`
	svc, err := parseService(src)
	if err != nil {
		t.Fatalf("parseService: %v", err)
	}
	if svc.modName != "math_svc" || svc.initName != "gusset_init_math_svc" {
		t.Fatalf("unexpected svc header: %+v", svc)
	}
	if len(svc.structs) != 1 || len(svc.enums) != 2 || len(svc.methods) != 2 {
		t.Fatalf("unexpected counts: structs=%d enums=%d methods=%d", len(svc.structs), len(svc.enums), len(svc.methods))
	}
	if svc.methods[0].opcode == 0 || svc.methods[1].opcode == 0 || svc.methods[0].opcode == svc.methods[1].opcode {
		t.Fatalf("opcodes must be nonzero and distinct: %x %x", svc.methods[0].opcode, svc.methods[1].opcode)
	}
	if !svc.methods[1].takesCtx {
		t.Fatalf("expected slow() to detect ctx: &JobContext")
	}

	out, err := generateGo(svc, "mathsvc", "gusset_math_svc")
	if err != nil {
		t.Fatalf("generateGo: %v", err)
	}
	code := string(out)
	for _, want := range []string{
		"//go:build gusset_math_svc",
		"#cgo noescape gusset_init_math_svc",
		"#cgo nocallback gusset_init_math_svc",
		"func InitMathSvc() error",
		"type MathSvcClient struct",
		"func (c *MathSvcClient) Calculate(",
		"func (c *MathSvcClient) Slow(",
		"func (e *MathError) Error() string",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("generated Go missing %q:\n%s", want, code)
		}
	}
}
