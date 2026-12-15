package pitfalls_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/gusset"
)

const diagModeDomainErr = 19

func TestDomainError_EndToEndIdentityAndNonPoisoning(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	_, err = h.Call(ctx, []byte{diagModeDomainErr, 0})
	if err == nil {
		t.Fatalf("expected domain error, got nil")
	}

	if !errors.Is(err, gusset.ErrDomain) {
		t.Fatalf("errors.Is(err, gusset.ErrDomain) = false for %v", err)
	}
	if !errors.Is(err, &gusset.DomainError{Code: 42}) {
		t.Fatalf("errors.Is(err, Code 42) = false for %v", err)
	}
	if !errors.Is(err, &gusset.DomainError{Code: 42, Kind: "diag.domain_error"}) {
		t.Fatalf("errors.Is(err, Code+Kind) = false for %v", err)
	}
	if errors.Is(err, &gusset.DomainError{Code: 99}) {
		t.Fatalf("errors.Is matched wrong code")
	}
	if errors.Is(err, &gusset.DomainError{Code: 42, Kind: "wrong.kind"}) {
		t.Fatalf("errors.Is matched wrong kind")
	}
	if errors.Is(err, gusset.ErrGeneric) ||
		errors.Is(err, gusset.ErrPanic) ||
		errors.Is(err, gusset.ErrPoisoned) ||
		errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("domain error must not match runtime sentinels: %v", err)
	}

	var dom *gusset.DomainError
	if !errors.As(err, &dom) {
		t.Fatalf("errors.As(err, &dom) = false for %v", err)
	}
	if dom.Code != 42 || dom.Kind != "diag.domain_error" || dom.Msg != "diagnostic domain error" {
		t.Fatalf("unexpected domain error fields: %+v", dom)
	}
	if !bytes.Equal(dom.Detail, []byte("diag-detail")) {
		t.Fatalf("Detail = %q, want %q", dom.Detail, "diag-detail")
	}

	// Domain error must NOT poison the handle.
	out, err := h.Call(ctx, []byte{0, 1, 2, 3})
	if err != nil {
		t.Fatalf("follow-up Call after domain error failed: %v", err)
	}
	if !bytes.Equal(out, []byte{0, 1, 2, 3}) {
		t.Fatalf("follow-up Call echoed %x, want 00010203", out)
	}
}

func TestDomainError_EmbeddedNULsRoundTripIntact(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	_, err = h.Call(context.Background(), []byte{diagModeDomainErr, 1})
	if err == nil {
		t.Fatalf("expected domain error, got nil")
	}
	var dom *gusset.DomainError
	if !errors.As(err, &dom) {
		t.Fatalf("errors.As failed: %v", err)
	}
	if dom.Code != 7 {
		t.Fatalf("Code = %d, want 7", dom.Code)
	}
	if dom.Kind != "diag\x00kind" {
		t.Fatalf("Kind = %q, want %q", dom.Kind, "diag\x00kind")
	}
	if dom.Msg != "msg\x00with\x00nul" {
		t.Fatalf("Msg = %q, want %q", dom.Msg, "msg\x00with\x00nul")
	}
	if !bytes.Equal(dom.Detail, []byte("det\x00ail\xff\xfe")) {
		t.Fatalf("Detail = %x, want %x", dom.Detail, []byte("det\x00ail\xff\xfe"))
	}
}

func TestDomainError_OversizedPayloadTruncatesAt32KiBOnUTF8Boundary(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	_, err = h.Call(context.Background(), []byte{diagModeDomainErr, 2})
	if err == nil {
		t.Fatalf("expected domain error, got nil")
	}
	var dom *gusset.DomainError
	if !errors.As(err, &dom) {
		t.Fatalf("errors.As failed: %v", err)
	}
	if dom.Code != 99 {
		t.Fatalf("Code = %d, want 99", dom.Code)
	}
	if !utf8.ValidString(dom.Kind) || !utf8.ValidString(dom.Msg) {
		t.Fatalf("truncated Kind/Msg must remain valid UTF-8")
	}
	total := 12 + len(dom.Kind) + len(dom.Msg) + len(dom.Detail)
	if total > 32*1024 {
		t.Fatalf("encoded envelope exceeded 32 KiB: %d bytes", total)
	}
	if len(dom.Msg) == 0 || !strings.HasPrefix(dom.Msg, "€€€") {
		t.Fatalf("expected truncated Euro signs in Msg, got len=%d", len(dom.Msg))
	}
}

func TestDomainError_PanickingIntoEngineErrorPoisonsHandle(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	_, err = h.Call(context.Background(), []byte{diagModeDomainErr, 3})
	if !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("expected ErrPanic from panicking Into<EngineError>, got %v", err)
	}
	if errors.Is(err, gusset.ErrDomain) {
		t.Fatalf("panicking Into<EngineError> must not match ErrDomain")
	}

	// Subsequent call must fail fast with ErrPoisoned.
	_, err = h.Call(context.Background(), []byte{0})
	if !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("expected ErrPoisoned after panic, got %v", err)
	}
}

func TestDomainError_DeadlinePrecedenceOverDomainError(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	// Mode [19, 4, 15] sleeps up to 150ms (polling ctx.is_cancelled) and then returns DomainError.
	// The 20ms deadline must win and surface context.DeadlineExceeded.
	_, err = h.Call(ctx, []byte{diagModeDomainErr, 4, 15})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if errors.Is(err, gusset.ErrDomain) {
		t.Fatalf("deadline cancellation must beat DomainError")
	}

	// Handle must remain healthy.
	out, err := h.Call(context.Background(), []byte{0, 7})
	if err != nil {
		t.Fatalf("follow-up Call failed: %v", err)
	}
	if !bytes.Equal(out, []byte{0, 7}) {
		t.Fatalf("follow-up Call echoed %x, want 0007", out)
	}
}
