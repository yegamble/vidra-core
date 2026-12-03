package imagenorm

import (
	"bytes"
	"context"
	"errors"
	"image"
	"testing"
	"time"
)

func TestBestEffortDownscalesAnOversizedImage(t *testing.T) {
	src := encPNG(t, quadrant(3000, 2000, 255))
	out := BestEffort(context.Background(), Avatar, src, ".png", "image/png")
	if !out.Normalized {
		t.Fatal("an oversized image must be normalised")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out.Data))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width > 512 || cfg.Height > 512 {
		t.Fatalf("not downscaled: %dx%d", cfg.Width, cfg.Height)
	}
	if out.Ext == "" || out.ContentType == "" {
		t.Fatalf("missing ext/content type: %+v", out)
	}
}

func TestBestEffortKeepsTheOriginalWhenNormalisingFails(t *testing.T) {
	src := []byte("\x89PNG\r\n\x1a\nnot really a png")
	out := BestEffort(context.Background(), Avatar, src, ".png", "image/png")
	if out.Normalized {
		t.Fatal("an undecodable image cannot be normalised")
	}
	if !bytes.Equal(out.Data, src) || out.Ext != ".png" || out.ContentType != "image/png" {
		t.Fatalf("original not passed through: %+v", out)
	}
	if out.Err == nil {
		t.Fatal("the fall-back must say why, so callers can count it")
	}
}

func TestBestEffortKeepsTheOriginalOnACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := encPNG(t, quadrant(64, 64, 255))
	out := BestEffort(ctx, Poster, src, ".png", "image/png")
	if out.Normalized {
		t.Fatal("a cancelled context must not normalise")
	}
	if !bytes.Equal(out.Data, src) || out.Ext != ".png" || out.ContentType != "image/png" {
		t.Fatalf("original not passed through: %+v", out)
	}
	if !errors.Is(out.Err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", out.Err)
	}
}

func TestBestEffortWithAFullGateKeepsTheOriginalWithoutWaiting(t *testing.T) {
	g := NewGate(1)
	if !g.TryEnter() {
		t.Fatal("empty gate refused")
	}
	src := encPNG(t, quadrant(3000, 2000, 255))
	start := time.Now()
	out := BestEffortWith(context.Background(), Poster, src, ".png", "image/png", Options{Wait: 30 * time.Second, Gate: g})
	if d := time.Since(start); d > time.Second {
		t.Fatalf("a full gate waited %v", d)
	}
	if out.Normalized || !bytes.Equal(out.Data, src) || !errors.Is(out.Err, ErrBusy) {
		t.Fatalf("want the original with ErrBusy: normalized=%v err=%v", out.Normalized, out.Err)
	}
	g.Leave()
	if out := BestEffortWith(context.Background(), Poster, src, ".png", "image/png", Options{Gate: g}); !out.Normalized {
		t.Fatalf("an open gate must normalise: %v", out.Err)
	}
	if !g.TryEnter() {
		t.Fatal("the gate slot was not released after the call")
	}
}

func TestBestEffortWithABusyBudgetKeepsTheOriginalWithinTheShortWait(t *testing.T) {
	if err := slots.Acquire(context.Background(), budget); err != nil {
		t.Fatal(err)
	}
	defer slots.Release(budget)
	src := encPNG(t, quadrant(3000, 2000, 255))
	start := time.Now()
	out := BestEffortWith(context.Background(), Poster, src, ".png", "image/png", Options{Wait: 100 * time.Millisecond})
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("waited %v on a 100ms wait", d)
	}
	if out.Normalized || !bytes.Equal(out.Data, src) || !errors.Is(out.Err, ErrBusy) {
		t.Fatalf("want the original with ErrBusy: normalized=%v err=%v", out.Normalized, out.Err)
	}
}
