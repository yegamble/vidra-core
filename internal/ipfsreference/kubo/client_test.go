package kubo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/vidra/vidra-core/internal/ipfs"
	"github.com/vidra/vidra-core/internal/ipfsreference"
)

const testToken = "reference-enroller-token"

var (
	rootCID = ipfs.DirCIDv1([]byte("root"))
	leafCID = ipfs.RawLeafCIDv1([]byte("leaf"))
)

// fakeKubo records every RPC and fails the test on any call this client must
// never make: an unknown command, or a recursive walk of anything other than a
// pin (on a nocopy node a recursive refs or DAG walk reads every raw leaf, and
// so re-downloads the catalogue from the bucket).
type fakeKubo struct {
	t     *testing.T
	mu    sync.Mutex
	calls []*http.Request
	parts []receivedPart
	reply func(w http.ResponseWriter, r *http.Request)
}

type receivedPart struct{ name, abspath, body string }

var allowedCommands = map[string]bool{
	"/api/v0/add": true, "/api/v0/pin/add": true, "/api/v0/pin/ls": true, "/api/v0/pin/rm": true,
	"/api/v0/refs": true, "/api/v0/block/rm": true, "/api/v0/filestore/ls": true,
}

func newFake(t *testing.T, reply func(w http.ResponseWriter, r *http.Request)) (*fakeKubo, *Client) {
	t.Helper()
	f := &fakeKubo{t: t, reply: reply}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, writeToken(t, testToken, 0o600), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fakeKubo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+testToken {
		f.t.Errorf("%s %s without the bearer token", r.Method, r.URL.Path)
	}
	if !allowedCommands[r.URL.Path] {
		f.t.Errorf("forbidden RPC %s", r.URL.Path)
	}
	if r.URL.Query().Has("recursive") && r.URL.Path != "/api/v0/pin/add" && r.URL.Path != "/api/v0/pin/rm" {
		f.t.Errorf("recursive flag sent to %s", r.URL.Path)
	}
	f.mu.Lock()
	f.calls = append(f.calls, r)
	f.mu.Unlock()
	if r.URL.Path == "/api/v0/add" {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			f.t.Errorf("add content type: %v", err)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil { // io.EOF, or a body the client aborted
				break
			}
			// Not p.FileName(): it keeps only the base name, and the
			// directory part of the path is what builds the tree.
			_, disp, _ := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
			body, _ := io.ReadAll(p)
			f.mu.Lock()
			f.parts = append(f.parts, receivedPart{disp["filename"], p.Header.Get("Abspath"), string(body)})
			f.mu.Unlock()
		}
	}
	f.reply(w, r)
}

func writeToken(t *testing.T, token string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func rows(w http.ResponseWriter, v ...any) {
	enc := json.NewEncoder(w)
	for _, row := range v {
		_ = enc.Encode(row)
	}
}

type addRow struct{ Name, Hash string }

func part(name string) Part {
	return Part{
		Name:    name,
		Abspath: "http://origin.invalid/v1/references/" + name,
		Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("bytes of " + name)), nil
		},
	}
}

func treeReply(w http.ResponseWriter, _ *http.Request) {
	rows(w, addRow{"720p/seg-0.ts", leafCID}, addRow{"master.m3u8", leafCID},
		addRow{"720p", rootCID}, addRow{"", rootCID})
}

func TestNewRefusesUnsafeToken(t *testing.T) {
	cases := map[string]string{
		"group-readable": writeToken(t, testToken, 0o640),
		"empty":          writeToken(t, " ", 0o600),
		"whitespace":     writeToken(t, "two words", 0o600),
		"missing":        filepath.Join(t.TempDir(), "absent"),
	}
	for name, p := range cases {
		if _, err := New("http://kubo.invalid:5001", p, nil); err == nil {
			t.Errorf("%s: New accepted the token file", name)
		}
	}
	if _, err := New("http://user:pw@kubo.invalid:5001", writeToken(t, testToken, 0o600), nil); err == nil {
		t.Error("New accepted an RPC URL carrying credentials")
	}
}

func TestAddSendsFrozenQuery(t *testing.T) {
	f, c := newFake(t, treeReply)
	root, err := c.Add(context.Background(), []Part{part("master.m3u8"), part("720p/seg-0.ts")})
	if err != nil {
		t.Fatal(err)
	}
	if root != rootCID {
		t.Fatalf("root = %q, want %q", root, rootCID)
	}
	if got := f.calls[0].URL.RawQuery; got != ipfsreference.AddQuery() {
		t.Fatalf("add query = %q, want the frozen %q", got, ipfsreference.AddQuery())
	}
	if len(f.parts) != 2 {
		t.Fatalf("parts = %d, want 2", len(f.parts))
	}
	for _, p := range f.parts {
		if p.abspath != "http://origin.invalid/v1/references/"+p.name || p.body != "bytes of "+p.name {
			t.Errorf("part %q: abspath %q body %q", p.name, p.abspath, p.body)
		}
	}
}

func TestAddCopyDropsOnlyNocopy(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) {
		rows(w, addRow{"master.m3u8", leafCID}, addRow{"", rootCID})
	})
	if _, err := c.AddCopy(context.Background(), []Part{part("master.m3u8")}); err != nil {
		t.Fatal(err)
	}
	want := strings.TrimPrefix(ipfsreference.AddQuery(), "nocopy=true&")
	if got := f.calls[0].URL.RawQuery; got != want {
		t.Fatalf("copy add query = %q, want %q", got, want)
	}
	if f.parts[0].abspath != "" {
		t.Fatalf("copy add sent Abspath %q", f.parts[0].abspath)
	}
}

func TestAddFailsOnStreamErrorTrailer(t *testing.T) {
	_, c := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-Stream-Error")
		treeReply(w, r)
		w.Header().Set("X-Stream-Error", "urlstore: fetch failed")
	})
	_, err := c.Add(context.Background(), []Part{part("master.m3u8"), part("720p/seg-0.ts")})
	if !errors.Is(err, ErrAddIncomplete) {
		t.Fatalf("err = %v, want ErrAddIncomplete", err)
	}
}

func TestAddRejectsInconsistentResponses(t *testing.T) {
	cases := map[string][]any{
		"no wrapping directory": {addRow{"master.m3u8", leafCID}, addRow{"720p/seg-0.ts", leafCID}},
		"row after the root":    {addRow{"master.m3u8", leafCID}, addRow{"720p/seg-0.ts", leafCID}, addRow{"", rootCID}, addRow{"720p", rootCID}},
		"duplicate file":        {addRow{"master.m3u8", leafCID}, addRow{"master.m3u8", leafCID}, addRow{"", rootCID}},
		"missing file":          {addRow{"master.m3u8", leafCID}, addRow{"", rootCID}},
		"unexpected entry":      {addRow{"master.m3u8", leafCID}, addRow{"720p/seg-0.ts", leafCID}, addRow{"other", rootCID}, addRow{"", rootCID}},
		"root is a raw leaf":    {addRow{"master.m3u8", leafCID}, addRow{"720p/seg-0.ts", leafCID}, addRow{"", leafCID}},
		"error row":             {map[string]string{"Message": "boom"}},
	}
	for name, body := range cases {
		_, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) { rows(w, body...) })
		if _, err := c.Add(context.Background(), []Part{part("master.m3u8"), part("720p/seg-0.ts")}); !errors.Is(err, ErrAddIncomplete) {
			t.Errorf("%s: err = %v, want ErrAddIncomplete", name, err)
		}
	}
}

func TestAddRefusesBadPartsBeforeCallingKubo(t *testing.T) {
	noAbspath := part("master.m3u8")
	noAbspath.Abspath = ""
	injected := part("master.m3u8")
	injected.Abspath += "\r\nAuthorization: x"
	cases := map[string][]Part{
		"none":        nil,
		"no abspath":  {noAbspath},
		"header crlf": {injected},
		"duplicate":   {part("a.ts"), part("a.ts")},
		"traversal":   {part("../a.ts")},
		"absolute":    {part("/a.ts")},
		"empty seg":   {part("a//b.ts")},
		"quote":       {part(`a".ts`)},
		"percent":     {part("a%20b.ts")},
		"file as dir": {part("a"), part("a/b.ts")},
	}
	for name, parts := range cases {
		f, c := newFake(t, treeReply)
		if _, err := c.Add(context.Background(), parts); err == nil {
			t.Errorf("%s: Add accepted the parts", name)
		}
		if len(f.calls) != 0 {
			t.Errorf("%s: Kubo was called", name)
		}
	}
}

func TestAddFailsWhenAPartCannotBeRead(t *testing.T) {
	broken := part("720p/seg-0.ts")
	broken.Open = func(context.Context) (io.ReadCloser, error) { return nil, errors.New("storage gone") }
	_, c := newFake(t, treeReply)
	if _, err := c.Add(context.Background(), []Part{part("master.m3u8"), broken}); err == nil {
		t.Fatal("Add succeeded although a part could not be read")
	}
}

func TestPinCalls(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v0/pin/ls" {
			rows(w, map[string]any{"Keys": map[string]any{rootCID: map[string]string{"Type": "recursive"}}})
			return
		}
		rows(w, map[string]any{"Pins": []string{rootCID}})
	})
	ctx := context.Background()
	if err := c.PinAdd(ctx, rootCID); err != nil {
		t.Fatal(err)
	}
	pinned, err := c.PinLs(ctx, rootCID)
	if err != nil || !pinned {
		t.Fatalf("PinLs = %v, %v; want true", pinned, err)
	}
	if err := c.PinRm(ctx, rootCID); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/api/v0/pin/add?arg=" + rootCID + "&recursive=true",
		"/api/v0/pin/ls?arg=" + rootCID + "&type=recursive",
		"/api/v0/pin/rm?arg=" + rootCID + "&recursive=true",
	}
	for i, r := range f.calls {
		if got := r.URL.Path + "?" + r.URL.RawQuery; got != want[i] {
			t.Errorf("call %d = %s, want %s", i, got, want[i])
		}
	}
	if err := c.PinAdd(ctx, "Qmnotacidv1"); err == nil || len(f.calls) != 3 {
		t.Error("PinAdd sent an invalid CID")
	}
}

// A pin/ls failure must not read as "not pinned": the enroller's answer to a
// missing pin is to re-add the video, which re-reads it from the bucket.
func TestPinLsDistinguishesNotPinnedFromFailure(t *testing.T) {
	notPinned := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		rows(w, map[string]any{"Message": fmt.Sprintf("path '%s' is not pinned", rootCID), "Type": "error"})
	}
	_, c := newFake(t, notPinned)
	if pinned, err := c.PinLs(context.Background(), rootCID); err != nil || pinned {
		t.Fatalf("not pinned: PinLs = %v, %v; want false, nil", pinned, err)
	}
	_, c = newFake(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		rows(w, map[string]any{"Message": "context deadline exceeded", "Type": "error"})
	})
	if _, err := c.PinLs(context.Background(), rootCID); err == nil {
		t.Fatal("a failing pin/ls read as not pinned")
	}
}
