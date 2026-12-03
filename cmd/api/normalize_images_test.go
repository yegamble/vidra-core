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

// The IPFS mirror is not told about rewritten images (Service.Reconcile only
// re-arms FAILED pins), so --apply must refuse while it is on, unless the
// operator says they accept that.
func TestNormalizeImagesRefusesApplyWhileTheIPFSMirrorIsOn(t *testing.T) {
	ack, _ := parseNormalizeImagesFlags([]string{"--apply", "--ipfs-mirror-acknowledged"}, io.Discard)
	plain, _ := parseNormalizeImagesFlags([]string{"--apply"}, io.Discard)
	dry, _ := parseNormalizeImagesFlags(nil, io.Discard)
	for name, tc := range map[string]struct {
		o       normalizeImagesOptions
		public  bool
		private bool
		refuse  bool
	}{
		"apply, mirror off":     {plain, false, false, false},
		"apply, public mirror":  {plain, true, false, true},
		"apply, private mirror": {plain, false, true, true},
		"apply, acknowledged":   {ack, true, true, false},
		"dry run, mirror on":    {dry, true, true, false},
	} {
		err := checkIPFSMirror(tc.o, tc.public, tc.private)
		if (err != nil) != tc.refuse {
			t.Errorf("%s: err=%v, want refuse=%v", name, err, tc.refuse)
		}
		if err != nil && !strings.Contains(err.Error(), "--ipfs-mirror-acknowledged") {
			t.Errorf("%s: message does not name the flag: %v", name, err)
		}
	}
}
