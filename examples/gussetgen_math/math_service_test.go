//go:build gusset_gussetgen_math

package gussetgen_math_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	mathsvc "github.com/bharathvbcr/gusset/examples/gussetgen_math"
)

func TestGussetgenMathService_GoldenAndPanicFirewall(t *testing.T) {
	// Idempotent init via OnceLock + sync.Once.
	if err := mathsvc.InitMathService(); err != nil {
		t.Fatalf("InitMathService (1st): %v", err)
	}
	if err := mathsvc.InitMathService(); err != nil {
		t.Fatalf("InitMathService (2nd): %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h, err := gusset.Open(gusset.WithPoolSize(2))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	c := mathsvc.NewMathServiceClient(h)

	// 1. Unicode special casing (Rust str::to_uppercase: ß -> SS)
	tr, err := c.TransformText(ctx, mathsvc.TextTransformRequest{Text: "straße", ToUppercase: true})
	if err != nil || tr.Transformed != "STRASSE" || tr.Length != 7 {
		t.Fatalf("TransformText(straße): got %+v, %v; want STRASSE, 7", tr, err)
	}

	// 2. Golden arithmetic & typed error vectors matching examples/uniffi_bindgen_go
	res, err := c.Calculate(ctx, mathsvc.CalculateRequest{Op: mathsvc.MathOpAdd, A: 1.5, B: 2.25})
	if err != nil || res.Result != 3.75 || res.OperationsTotal != 1 {
		t.Fatalf("Add: got %+v, %v", res, err)
	}

	res, err = c.Calculate(ctx, mathsvc.CalculateRequest{Op: mathsvc.MathOpMultiply, A: 3, B: 4})
	if err != nil || res.Result != 12 || res.OperationsTotal != 2 {
		t.Fatalf("Multiply: got %+v, %v", res, err)
	}

	_, err = c.Calculate(ctx, mathsvc.CalculateRequest{Op: mathsvc.MathOpDivide, A: 1, B: 0})
	var me *mathsvc.MathError
	if !errors.As(err, &me) || me.Tag != mathsvc.MathErrorDivisionByZero || me.DivisionByZero != "division by zero" {
		t.Fatalf("DivideByZero: got %v, want MathErrorDivisionByZero", err)
	}

	_, err = c.Calculate(ctx, mathsvc.CalculateRequest{Op: mathsvc.MathOpSqrt, A: -1})
	if !errors.As(err, &me) || me.Tag != mathsvc.MathErrorNegativeRoot || me.NegativeRoot != "cannot compute square root of negative number" {
		t.Fatalf("SqrtNegative: got %v, want MathErrorNegativeRoot", err)
	}

	_, err = c.Calculate(ctx, mathsvc.CalculateRequest{Op: mathsvc.MathOpPower, A: 2, B: 3})
	if !errors.As(err, &me) || me.Tag != mathsvc.MathErrorUnknownOp || me.UnknownOp != "unsupported operation: Power" {
		t.Fatalf("UnknownOp: got %v, want MathErrorUnknownOp", err)
	}

	res, err = c.Calculate(ctx, mathsvc.CalculateRequest{Op: mathsvc.MathOpSubtract, A: 10, B: 4})
	if err != nil || res.Result != 6 || res.OperationsTotal != 3 {
		t.Fatalf("Subtract: got %+v, %v", res, err)
	}

	res, err = c.Calculate(ctx, mathsvc.CalculateRequest{Op: mathsvc.MathOpDivide, A: 9, B: 3})
	if err != nil || res.Result != 3 || res.OperationsTotal != 4 {
		t.Fatalf("Divide: got %+v, %v", res, err)
	}

	res, err = c.Calculate(ctx, mathsvc.CalculateRequest{Op: mathsvc.MathOpSqrt, A: 16})
	if err != nil || math.Abs(res.Result-4) > 0 || res.OperationsTotal != 5 {
		t.Fatalf("Sqrt: got %+v, %v", res, err)
	}

	// 3. TransformText golden vectors
	tr, err = c.TransformText(ctx, mathsvc.TextTransformRequest{Text: "héllo", ToUppercase: true, Reverse: true})
	if err != nil || tr.Transformed != "OLLÉH" || tr.Length != 6 {
		t.Fatalf("TransformText(héllo): got %+v, %v", tr, err)
	}
	tr, err = c.TransformText(ctx, mathsvc.TextTransformRequest{Text: "abc"})
	if err != nil || tr.Transformed != "abc" || tr.Length != 3 {
		t.Fatalf("TransformText(abc): got %+v, %v", tr, err)
	}
	tr, err = c.TransformText(ctx, mathsvc.TextTransformRequest{ToUppercase: true, Reverse: true})
	if err != nil || tr.Transformed != "" || tr.Length != 0 {
		t.Fatalf("TransformText(empty): got %+v, %v", tr, err)
	}

	// 4. Slow job completion and cooperative deadline cancellation
	slow, err := c.ExecuteSlowJob(ctx, 40)
	if err != nil || slow.Status != "completed" {
		t.Fatalf("ExecuteSlowJob(40ms): got %+v, %v", slow, err)
	}
	shortCtx, shortCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer shortCancel()
	if _, err := c.ExecuteSlowJob(shortCtx, 2000); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ExecuteSlowJob cancel: got %v, want context.DeadlineExceeded", err)
	}

	// 5. Panic firewall: deliberate Rust panic returns ErrPanic and poisons handle
	if err := c.TriggerPanic(ctx); !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("TriggerPanic: got %v, want gusset.ErrPanic", err)
	}
	if _, err := c.TransformText(ctx, mathsvc.TextTransformRequest{Text: "after"}); !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("after panic: got %v, want gusset.ErrPoisoned", err)
	}

	// 6. Fresh handle recovers and reaches the same registered engine
	h2, err := gusset.Open(gusset.WithPoolSize(1))
	if err != nil {
		t.Fatalf("Open after panic: %v", err)
	}
	defer h2.Close()
	c2 := mathsvc.NewMathServiceClient(h2)
	res, err = c2.Calculate(ctx, mathsvc.CalculateRequest{Op: mathsvc.MathOpAdd, A: 2, B: 3})
	if err != nil || res.Result != 5 || res.OperationsTotal != 6 {
		t.Fatalf("Calculate on fresh handle: got %+v, %v; want 5, 6", res, err)
	}
}
