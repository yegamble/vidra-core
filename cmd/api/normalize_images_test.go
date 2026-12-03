package main

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/imagenorm"
)

func TestNormalizeImagesDefaultsToDryRun(t *testing.T) {
	o, err := parseNormalizeImagesFlags(nil, io.Discard)
	if err != nil || o.apply || o.concurrency != 1 || o.limit != 0 || o.classes != nil || o.timeout != 6*time.Hour {
		t.Fatalf("defaults: %+v, %v", o, err)
	}
	if o, _ := parseNormalizeImagesFlags([]string{"--dry-run"}, io.Discard); o.apply {
		t.Fatal("--dry-run applied")
	}
	if o, _ := parseNormalizeImagesFlags([]string{"--apply"}, io.Discard); !o.apply {
		t.Fatal("--apply did not apply")
	}
}

func TestNormalizeImagesFlagValidation(t *testing.T) {
	for name, args := range map[string][]string{
		"contradiction":    {"--apply", "--dry-run"},
		"concurrency high": {"--concurrency", "5"},
		"concurrency zero": {"--concurrency", "0"},
		"negative limit":   {"--limit", "-1"},
		"unknown class":    {"--class", "avatar,video"},
		"positional":       {"everything"},
		"zero timeout":     {"--timeout", "0s"},
	} {
		if _, err := parseNormalizeImagesFlags(args, io.Discard); err == nil {
			t.Errorf("%s: accepted %v", name, args)
		}
	}
	o, err := parseNormalizeImagesFlags([]string{"--class", "Avatar, poster", "--limit", "7", "--concurrency", "4"}, io.Discard)
	if err != nil || !o.classes[imagenorm.Avatar] || !o.classes[imagenorm.Poster] || len(o.classes) != 2 || o.limit != 7 || o.concurrency != 4 {
		t.Fatalf("%+v, %v", o, err)
	}
	if code := runNormalizeImages([]string{"--concurrency", "9"}, io.Discard, &strings.Builder{}); code != 1 {
		t.Fatalf("bad flags exit %d", code)
	}
}
