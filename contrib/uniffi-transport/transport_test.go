package uniffitransport_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	uniffitransport "github.com/bharathvbcr/gusset/contrib/uniffi-transport"
)

func TestGussetTransport_ThresholdRoutingAndZeroLeaks(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	tr := uniffitransport.NewGussetTransport(h)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sizes := []int{
		1,
		64,
		4096,
		4097,
		64 * 1024,
		1024 * 1024,
	}

	for _, sz := range sizes {
		t.Run(fmt.Sprintf("%dB", sz), func(t *testing.T) {
			payload := make([]byte, sz)
			// Diagnostic mode 0 echoes input bytes verbatim.
			payload[0] = 0
			for i := 1; i < len(payload); i++ {
				payload[i] = byte(i%251 + 1)
			}

			got, err := tr.Call(ctx, payload)
			if err != nil {
				t.Fatalf("Call(%d bytes): %v", sz, err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("Call(%d bytes): response mismatch (got len %d)", sz, len(got))
			}

			if live := gusset.Stats().LiveBytes; live != 0 {
				t.Fatalf("after Call(%d bytes): Stats().LiveBytes = %d, want 0", sz, live)
			}
		})
	}
}

func TestGussetTransport_SubmitWaitLargePayloads(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	tr := uniffitransport.NewGussetTransport(h)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, sz := range []int{4096, 4097, 64 * 1024} {
		payload := make([]byte, sz)
		payload[0] = 0
		for i := 1; i < len(payload); i++ {
			payload[i] = byte(i)
		}

		ticket, err := tr.Submit(ctx, payload)
		if err != nil {
			t.Fatalf("Submit(%d bytes): %v", sz, err)
		}
		got, err := tr.Wait(ctx, ticket)
		if err != nil {
			t.Fatalf("Wait(%d bytes): %v", sz, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("Submit/Wait(%d bytes): response mismatch", sz)
		}
	}
	if live := gusset.Stats().LiveBytes; live != 0 {
		t.Fatalf("after Submit/Wait: Stats().LiveBytes = %d, want 0", live)
	}
}

func TestGussetTransport_ConcurrentLargePayloads(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	tr := uniffitransport.NewGussetTransport(h)
	const workers = 32
	const payloadSize = 64 * 1024

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			payload := make([]byte, payloadSize)
			payload[0] = 0
			payload[1] = byte(id)
			payload[payloadSize-1] = byte(id ^ 0x5A)

			got, err := tr.Call(ctx, payload)
			if err != nil {
				errCh <- fmt.Errorf("worker %d: %w", id, err)
				return
			}
			if !bytes.Equal(got, payload) {
				errCh <- fmt.Errorf("worker %d: payload mismatch", id)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if live := gusset.Stats().LiveBytes; live != 0 {
		t.Fatalf("after concurrent 64KiB calls: Stats().LiveBytes = %d, want 0", live)
	}
}

func TestGussetTransport_PanicAndPoisonMapping(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	tr := uniffitransport.NewGussetTransport(h)
	ctx := context.Background()

	// Diagnostic mode 1 triggers a panic.
	if _, err := tr.Call(ctx, []byte{1}); !errors.Is(err, uniffitransport.ErrEnginePanic) {
		t.Fatalf("panic call: got %v, want ErrEnginePanic", err)
	}
	if _, err := tr.Call(ctx, []byte{0, 1}); !errors.Is(err, uniffitransport.ErrHandlePoisoned) {
		t.Fatalf("after panic: got %v, want ErrHandlePoisoned", err)
	}
	// Large payload on poisoned handle also returns ErrHandlePoisoned without leaking.
	big := make([]byte, 8192)
	if _, err := tr.Call(ctx, big); !errors.Is(err, uniffitransport.ErrHandlePoisoned) {
		t.Fatalf("large call after panic: got %v, want ErrHandlePoisoned", err)
	}
	if live := gusset.Stats().LiveBytes; live != 0 {
		t.Fatalf("after poisoned calls: Stats().LiveBytes = %d, want 0", live)
	}
}
