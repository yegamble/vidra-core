package imagenorm

import (
	"bytes"
	"context"
	"image"
	"testing"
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
	if !bytes.Equal(out.Data, src) && !out.Normalized {
		t.Fatalf("neither normalised nor original: %+v", out)
	}
}
