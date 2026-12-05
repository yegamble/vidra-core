package qoe

import "testing"

// TestClassifyOrigins walks the whole vocabulary, including the case that makes
// the vocabulary bounded at all: an origin nobody configured collapses into
// 'other' rather than becoming a dimension value of its own.
func TestClassifyOrigins(t *testing.T) {
	c := NewClassifier(
		"https://cdn.example.com/media",
		"https://gateway.example.org",
		"https://s3.example.net",
		"https://vidra.example.com",
	)
	cases := []struct {
		name string
		url  string
		want DeliverySource
	}{
		{"cdn exact", "https://cdn.example.com/media", SourceCDN},
		{"cdn under path", "https://cdn.example.com/media/videos/a/hls/master.m3u8", SourceCDN},
		{"cdn with cache buster", "https://cdn.example.com/media/videos/a/seg.ts?v=7", SourceCDN},
		{"ipfs gateway", "https://gateway.example.org/ipfs/bafy.../720p/seg.ts", SourceIPFSGateway},
		{"presigned object store", "https://s3.example.net/bucket/key?X-Amz-Signature=deadbeef", SourcePresigned},
		{"own origin", "https://vidra.example.com/api/v1/videos/a/hls/master.m3u8", SourceAPIProxy},
		{"origin-relative", "/api/v1/videos/a/hls/master.m3u8", SourceAPIProxy},
		{"host casing is irrelevant", "https://CDN.Example.COM/media/x.ts", SourceCDN},

		// The bounded-cardinality rule, stated as tests.
		{"unknown host", "https://someone-elses-cdn.test/media/x.ts", SourceOther},
		{"empty", "", SourceOther},
		{"not a url", "not a url at all", SourceOther},
		{"non-http scheme", "ipfs://bafy.../seg.ts", SourceOther},
		{"protocol-relative is not same-origin", "//cdn.example.com/media/x.ts", SourceOther},

		// A path under the CDN's HOST but not under its configured BASE is not
		// the CDN's — the base carries a path for a reason.
		{"cdn host outside the configured base", "https://cdn.example.com/other/x.ts", SourceOther},

		// The prefix-boundary trap: a bare HasPrefix would attribute an
		// attacker-chosen host's latency to the operator's CDN.
		{"lookalike host", "https://cdn.example.com.attacker.test/media/x.ts", SourceOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := c.Classify(tc.url); got != tc.want {
				t.Errorf("Classify(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

// TestClassifyPrefersTheLongerBase: an operator may host the CDN or the gateway
// under a path of the public origin. Matching the public origin first would
// classify every one of those as api-proxy while looking entirely correct, which
// is the failure this ordering exists to prevent.
func TestClassifyPrefersTheLongerBase(t *testing.T) {
	c := NewClassifier(
		"https://vidra.example.com/edge",
		"",
		"",
		"https://vidra.example.com",
	)
	if got := c.Classify("https://vidra.example.com/edge/videos/a/seg.ts"); got != SourceCDN {
		t.Errorf("Classify under the nested CDN base = %q, want %q", got, SourceCDN)
	}
	if got := c.Classify("https://vidra.example.com/api/v1/videos/a/seg.ts"); got != SourceAPIProxy {
		t.Errorf("Classify under the public origin = %q, want %q", got, SourceAPIProxy)
	}
}

// TestClassifyWithNothingConfigured is the default local install: no CDN, no
// gateway, no object store, and often no PUBLIC_BASE_URL either. A relative URL
// still classifies correctly, because a relative fetch cannot have gone anywhere
// but this origin.
func TestClassifyWithNothingConfigured(t *testing.T) {
	c := NewClassifier("", "", "", "")
	if got := c.Classify("/api/v1/videos/a/hls/master.m3u8"); got != SourceAPIProxy {
		t.Errorf("relative URL = %q, want %q", got, SourceAPIProxy)
	}
	if got := c.Classify("https://anything.test/x"); got != SourceOther {
		t.Errorf("absolute URL with nothing configured = %q, want %q", got, SourceOther)
	}
	var nilC *Classifier
	if got := nilC.Classify("https://anything.test/x"); got != SourceOther {
		t.Errorf("nil classifier = %q, want %q", got, SourceOther)
	}
}

// TestClassifyNeverInventsOriginLive: the source is reserved for phase-4 item 7
// and nothing can classify into it today. A live beacon arriving before that
// item lands must not be quietly attributed to some other source's numbers by
// accident, nor produce a value the vocabulary has not accounted for.
func TestClassifyNeverInventsOriginLive(t *testing.T) {
	c := NewClassifier("https://cdn.example.com", "https://gw.example.org", "https://s3.example.net", "https://vidra.example.com")
	for _, u := range []string{"/live/abc/index.m3u8", "https://vidra.example.com/live/abc/seg.ts", "https://elsewhere.test/live/seg.ts"} {
		if got := c.Classify(u); got == SourceOriginLive {
			t.Errorf("Classify(%q) = %q; origin-live is reserved and cannot be derived yet", u, got)
		}
	}
}

// TestClassifyIPFSVerified: verified IPFS playback is served SAME-ORIGIN under
// /ipfs/, so without its own rule it would be counted as api-proxy and the
// first-frame comparison the ruling asks for (§0.4) could never be made.
func TestClassifyIPFSVerified(t *testing.T) {
	c := NewClassifier(
		"https://cdn.example.com/media",
		"https://gateway.example.org",
		"https://s3.example.net",
		"https://example.com",
	)
	cases := []struct {
		name string
		url  string
		want DeliverySource
	}{
		{"origin-relative playlist", "/ipfs/bafybeigdyrzt/master.m3u8", SourceIPFSVerified},
		{"origin-relative segment with query", "/ipfs/bafybeigdyrzt/720p/seg-1.m4s?v=2", SourceIPFSVerified},
		{"absolute under the public base", "https://example.com/ipfs/bafybeigdyrzt/master.m3u8", SourceIPFSVerified},
		{"absolute, host casing", "https://EXAMPLE.com/ipfs/bafybeigdyrzt/seg.m4s", SourceIPFSVerified},

		// The API-proxied reference route stays what it is: bytes through the API.
		{"api-proxied reference route", "/api/v1/videos/a/ipfs-reference/master.m3u8", SourceAPIProxy},
		{"api-proxied reference route, absolute", "https://example.com/api/v1/videos/a/ipfs-reference/master.m3u8", SourceAPIProxy},
		// A path that merely starts with the letters is not the route.
		{"relative lookalike path", "/ipfsx/bafy/master.m3u8", SourceAPIProxy},
		{"absolute lookalike path", "https://example.com/ipfs-old/bafy/master.m3u8", SourceAPIProxy},
		// The configured gateway keeps its own name; only same-origin is verified.
		{"configured gateway", "https://gateway.example.org/ipfs/bafy/seg.ts", SourceIPFSGateway},
		// The prefix-boundary trap, again: an attacker-chosen host is not ours.
		{"lookalike host", "https://example.com.attacker.test/ipfs/x", SourceOther},
		{"protocol-relative", "//example.com/ipfs/x", SourceOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := c.Classify(tc.url); got != tc.want {
				t.Errorf("Classify(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

// TestClassifyIPFSVerifiedWithoutPublicBase is the default local install: no
// PUBLIC_BASE_URL. A relative /ipfs/ fetch still cannot have left this origin.
func TestClassifyIPFSVerifiedWithoutPublicBase(t *testing.T) {
	c := NewClassifier("", "", "", "")
	if got := c.Classify("/ipfs/bafy/master.m3u8"); got != SourceIPFSVerified {
		t.Errorf("relative /ipfs/ with nothing configured = %q, want %q", got, SourceIPFSVerified)
	}
}

// TestClassifySameOriginGatewayIsNotVerified: when IPFS_GATEWAY_URL shares
// this origin, same-origin /ipfs/ is the trusted gateway — unverified bytes —
// and a beacon carries only a path. Counting it as ipfs-verified would pollute
// the first-frame comparison the source exists for, so it stays ipfs-gateway.
func TestClassifySameOriginGatewayIsNotVerified(t *testing.T) {
	for _, gw := range []string{"https://example.com", "https://example.com/ipfs", "https://EXAMPLE.com/"} {
		t.Run(gw, func(t *testing.T) {
			c := NewClassifier("", gw, "", "https://example.com")
			if c.MeasuresIPFSVerified() {
				t.Error("MeasuresIPFSVerified() = true with a same-origin gateway; boot would not warn")
			}
			for _, u := range []string{"/ipfs/bafy/master.m3u8", "https://example.com/ipfs/bafy/seg.m4s"} {
				if got := c.Classify(u); got != SourceIPFSGateway {
					t.Errorf("Classify(%q) = %q, want %q", u, got, SourceIPFSGateway)
				}
			}
			// The proxy route is unaffected on the path-scoped gateway form.
			if gw == "https://example.com/ipfs" {
				if got := c.Classify("/api/v1/videos/a/hls/master.m3u8"); got != SourceAPIProxy {
					t.Errorf("relative api route = %q, want %q", got, SourceAPIProxy)
				}
			}
		})
	}
	// A gateway on another origin leaves same-origin /ipfs/ verified.
	c := NewClassifier("", "https://gateway.example.org", "", "https://example.com")
	if !c.MeasuresIPFSVerified() {
		t.Error("MeasuresIPFSVerified() = false with a gateway on another origin")
	}
	if got := c.Classify("/ipfs/bafy/master.m3u8"); got != SourceIPFSVerified {
		t.Errorf("relative /ipfs/ with an off-origin gateway = %q, want %q", got, SourceIPFSVerified)
	}
}
