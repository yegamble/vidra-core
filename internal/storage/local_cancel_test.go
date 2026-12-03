package storage

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// TestLocalPutHonoursCancelledContext: a context already done when Put starts
// writes nothing.
func TestLocalPutHonoursCancelledContext(t *testing.T) {
	b := newLocal(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Put(ctx, "k/obj", bytes.NewReader([]byte("data"))); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put with cancelled ctx: err = %v, want context.Canceled", err)
	}
	if ok, _ := b.Exists(context.Background(), "k/obj"); ok {
		t.Fatal("cancelled Put left an object behind")
	}
}

// cancelAfterFirst yields chunk-sized reads forever and cancels its context
// after the first one, standing in for a client that goes away mid-upload.
type cancelAfterFirst struct {
	cancel context.CancelFunc
	reads  int
}

func (r *cancelAfterFirst) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 2 {
		r.cancel()
	}
	if r.reads > 1000 {
		return 0, errors.New("copy did not stop after cancellation")
	}
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

// TestLocalPutStopsBetweenChunks: cancellation during the copy stops it and
// leaves no partial object at the final key.
func TestLocalPutStopsBetweenChunks(t *testing.T) {
	b := newLocal(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &cancelAfterFirst{cancel: cancel}
	if _, err := b.Put(ctx, "k/obj", r); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put cancelled mid-copy: err = %v, want context.Canceled", err)
	}
	if r.reads > 3 {
		t.Errorf("copy kept reading after cancellation: %d reads", r.reads)
	}
	if ok, _ := b.Exists(context.Background(), "k/obj"); ok {
		t.Fatal("cancelled Put left a partial object at the final key")
	}
}
