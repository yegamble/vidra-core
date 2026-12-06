package ipfsreference

import (
	"net/url"
	"strings"
	"testing"
)

// The add query is frozen by the 2026-12-05 rulings (spec §0.5): changing any
// of these after the first catalogue enrolment produces different roots for
// the same bytes, so every enrolled video would have to be re-read from the
// bucket. This literal is deliberately written out rather than derived from the
// constants, so an edit to either side fails here.
func TestAddQueryIsFrozen(t *testing.T) {
	const want = "nocopy=true&pin=false&cid-version=1&raw-leaves=true&chunker=size-1048576&wrap-with-directory=true&progress=false"
	if got := AddQuery(); got != want {
		t.Fatalf("AddQuery() = %q, want %q", got, want)
	}
	if Chunker != "size-1048576" || ChunkSize != 1<<20 || CIDVersion != 1 || !RawLeaves || !WrapWithDirectory {
		t.Fatalf("frozen parameters changed: chunker=%q size=%d cid=%d raw=%v wrap=%v",
			Chunker, ChunkSize, CIDVersion, RawLeaves, WrapWithDirectory)
	}
}

// The query never asks for a recursive walk of anything and never pins: the
// enroller pins only after it has checked the root.
func TestAddQueryNeverPinsOrRecurses(t *testing.T) {
	q, err := url.ParseQuery(AddQuery())
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("pin") != "false" {
		t.Fatalf("pin = %q, want false", q.Get("pin"))
	}
	if q.Has("recursive") {
		t.Fatal("add query must not carry a recursive flag")
	}
	if q.Get("chunker") != Chunker {
		t.Fatalf("chunker = %q, want %q", q.Get("chunker"), Chunker)
	}
}

const (
	testVideo  = "0b9b4c6e-2f1a-4d3e-9c8b-7a6f5e4d3c2b"
	testMaster = "streaming-playlists/" + testVideo + "/r1/master.m3u8"
	testSHA    = "03e71c6d7dc6bd4e89ceaf32f6488ca0aa69b0de784b706cac5818d680e9d97f" // sha256("segment")
	testOID    = "5eeabbebf826f4123e00afe1094351fb26a238c58750f999533a282ba86df270"
)

// Kubo records the origin URL of every nocopy leaf, so the URL form and the
// gateway namespace are frozen with the add parameters. Literals, not the
// constants, so an edit on either side fails here.
func TestOriginURLIsFrozen(t *testing.T) {
	got, err := OriginURL(testVideo, testOID)
	if err != nil {
		t.Fatal(err)
	}
	const want = "http://ipfs-reference-origin:8785/v1/references/" + testVideo + "/" + testOID
	if got != want {
		t.Fatalf("OriginURL = %q, want %q", got, want)
	}
	if GatewayPathPrefix != "/ipfs/" {
		t.Fatalf("GatewayPathPrefix = %q, want /ipfs/", GatewayPathPrefix)
	}
	if err := CheckOriginURL(got); err != nil {
		t.Fatalf("CheckOriginURL refused the builder's own URL: %v", err)
	}
}

func TestOriginURLRefusesInputsThatLeaveTheRoute(t *testing.T) {
	cases := map[string][2]string{
		"upper-case video":   {strings.ToUpper(testVideo), testOID},
		"not a uuid":         {"../../admin", testOID},
		"video with slash":   {testVideo + "/x", testOID},
		"short oid":          {testVideo, testOID[:63]},
		"upper-case oid":     {testVideo, strings.ToUpper(testOID)},
		"oid with traversal": {testVideo, "../" + testOID[3:]},
		"empty":              {"", ""},
	}
	for name, in := range cases {
		if got, err := OriginURL(in[0], in[1]); err == nil {
			t.Errorf("%s: OriginURL built %q", name, got)
		}
	}
}

// The reference client hands every nocopy Abspath to Kubo, which then fetches
// that URL on each block read. Anything but the frozen origin route is refused:
// another host, a filesystem path, or a URL a parser would read differently.
func TestCheckOriginURLRefusesAnythingOutsideTheOriginPrefix(t *testing.T) {
	route := "/v1/references/" + testVideo + "/" + testOID
	refused := []string{
		"",
		"/var/lib/vidra/storage/seg.m4s",
		"file:///etc/passwd",
		"https://ipfs-reference-origin:8785" + route,
		"http://ipfs-reference-origin" + route,
		"http://ipfs-reference-origin:8786" + route,
		"http://example.com" + route,
		"http://ipfs-reference-origin:8785@example.com" + route,
		"http://IPFS-REFERENCE-ORIGIN:8785" + route,
		"http://ipfs-reference-origin:8785" + route + "/",
		"http://ipfs-reference-origin:8785" + route + "?x=1",
		"http://ipfs-reference-origin:8785" + route + "#x",
		"http://ipfs-reference-origin:8785/v1/references/" + testVideo + "/../" + testOID,
		"http://ipfs-reference-origin:8785/v1/references//" + testOID,
		"http://ipfs-reference-origin:8785/v1/references/" + testVideo,
		"http://ipfs-reference-origin:8785/v1/other/" + testVideo + "/" + testOID,
		"http://ipfs-reference-origin:8785/v1/references/" + testVideo + "/" + testOID[:62] + "%41",
		"http://ipfs-reference-origin:8785//v1/references/" + testVideo + "/" + testOID,
	}
	for _, u := range refused {
		if err := CheckOriginURL(u); err == nil {
			t.Errorf("CheckOriginURL accepted %q", u)
		}
	}
}

// The origin parses the raw request target with the same rule the enroller's
// URL check uses, so the two cannot drift: every refused Abspath above is also
// refused as a request target once the origin base is stripped.
func TestParseOriginPathAgreesWithCheckOriginURL(t *testing.T) {
	video, oid, err := ParseOriginPath("/v1/references/" + testVideo + "/" + testOID)
	if err != nil || video != testVideo || oid != testOID {
		t.Fatalf("ParseOriginPath = %q, %q, %v", video, oid, err)
	}
	for _, target := range []string{
		"", "/", "/v1/references/" + testVideo,
		"/v1/references/" + testVideo + "/" + testOID + "/",
		"/v1/references/" + testVideo + "/" + testOID + "/x",
		"/v1/references/" + testVideo + "/" + testOID + "?x=1",
		"/v1/references/" + strings.ToUpper(testVideo) + "/" + testOID,
		"//v1/references/" + testVideo + "/" + testOID,
		"/v1/references/" + testVideo + "/../" + testOID,
		"http://ipfs-reference-origin:8785/v1/references/" + testVideo + "/" + testOID,
	} {
		if _, _, err := ParseOriginPath(target); err == nil {
			t.Errorf("ParseOriginPath accepted %q", target)
		}
	}
}

// The oid derivation is frozen (spec §0.5) and, by the 2026-12-05 ruling, holds
// no S3 version id. The golden value was computed outside Go:
//
//	python3 -c 'import hashlib; print(hashlib.sha256("\0".join([video, master,
//	    "720p/seg-00001.m4s", "2097152", sha]).encode()).hexdigest())'
func TestOIDGolden(t *testing.T) {
	got, err := OID(testVideo, testMaster, "720p/seg-00001.m4s", 2<<20, testSHA)
	if err != nil {
		t.Fatal(err)
	}
	if got != testOID {
		t.Fatalf("OID = %q, want the frozen %q", got, testOID)
	}
}

// Every field is bound: two objects that differ in any one of them must not
// share an origin route. Inputs that could make the NUL-joined preimage
// ambiguous, or the oid differ for the same object, are refused.
func TestOIDBindsEveryFieldAndRefusesAmbiguousInput(t *testing.T) {
	base := []any{testVideo, testMaster, "720p/seg-00001.m4s", int64(2 << 20), testSHA}
	other := []any{"1b9b4c6e-2f1a-4d3e-9c8b-7a6f5e4d3c2b", "streaming-playlists/" + testVideo + "/r2/master.m3u8",
		"720p/seg-00002.m4s", int64(2<<20 + 1), strings.Repeat("0", 64)}
	for i := range base {
		in := append([]any(nil), base...)
		in[i] = other[i]
		got, err := OID(in[0].(string), in[1].(string), in[2].(string), in[3].(int64), in[4].(string))
		if err != nil || got == testOID {
			t.Errorf("field %d: OID = %q, %v; want a different oid", i, got, err)
		}
	}
	bad := map[string][]any{
		"upper-case video":  {strings.ToUpper(testVideo), testMaster, "a.m4s", int64(1), testSHA},
		"master with nul":   {testVideo, testMaster + "\x00x", "a.m4s", int64(1), testSHA},
		"absolute master":   {testVideo, "/" + testMaster, "a.m4s", int64(1), testSHA},
		"rel traversal":     {testVideo, testMaster, "../a.m4s", int64(1), testSHA},
		"rel empty segment": {testVideo, testMaster, "720p//a.m4s", int64(1), testSHA},
		"rel empty":         {testVideo, testMaster, "", int64(1), testSHA},
		"negative size":     {testVideo, testMaster, "a.m4s", int64(-1), testSHA},
		"upper-case sha256": {testVideo, testMaster, "a.m4s", int64(1), strings.ToUpper(testSHA)},
		"short sha256":      {testVideo, testMaster, "a.m4s", int64(1), testSHA[:63]},
	}
	for name, in := range bad {
		if got, err := OID(in[0].(string), in[1].(string), in[2].(string), in[3].(int64), in[4].(string)); err == nil {
			t.Errorf("%s: OID = %q, want an error", name, got)
		}
	}
}
