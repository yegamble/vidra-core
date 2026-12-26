// Package kubo is the Kubo RPC client for the reference IPFS node.
//
// It holds the node's bearer token, which can add, pin and remove blocks. The
// 2026-12-05 rulings (spec §0.3) keep that credential away from the api and the
// worker, so only the enroller may import this package
// (TestOnlyTheEnrollerImportsTheReferenceClient). internal/ipfs is the client
// the rest of core uses; it has no Abspath parts and no withdrawal calls.
//
// The node stores URL references instead of bytes (nocopy), so opening a raw
// leaf makes it fetch that leaf from the bucket. The client therefore never
// issues refs or any DAG walk (Kubo's refs fetches every child it prints, even
// without its recursive flag), and reads links only from a dag-pb node's own
// block: on this node a walk re-downloads every video it covers.
package kubo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"syscall"
	"unicode"

	"github.com/vidra/vidra-core/internal/ipfs"
	"github.com/vidra/vidra-core/internal/ipfsreference"
)

var (
	// ErrAddIncomplete means Kubo did not report the complete wrapped tree.
	// No root is returned: a partial add must never be pinned.
	ErrAddIncomplete = errors.New("kubo: add did not complete the tree")
	// ErrInvalidPart means the caller's parts were refused before any RPC.
	ErrInvalidPart = errors.New("kubo: invalid add part")
)

// Part is one file of a playback tree. Name is its path inside the wrapping
// directory. Abspath is the origin URL the node records for nocopy reads; Add
// requires it to be an ipfsreference.OriginURL and AddCopy ignores it. Open is called once, when the part is
// streamed, so a storage reader is not held open while earlier parts upload.
type Part struct {
	Name    string
	Abspath string
	Open    func(context.Context) (io.ReadCloser, error)
}

// Client calls the reference node's RPC with its bearer token.
type Client struct {
	rpc   string
	token string
	http  *http.Client
}

// New reads the bearer token from tokenFile, which must be a private regular
// file. hc may be nil; redirects are refused either way so the token is never
// replayed to another address.
func New(rpcURL, tokenFile string, hc *http.Client) (*Client, error) {
	u, err := url.Parse(rpcURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("kubo: RPC URL must be http(s)://host:port with no credentials or path")
	}
	token, err := readToken(tokenFile)
	if err != nil {
		return nil, err
	}
	// The transport is always one this package controls, with no proxy, so the
	// token is never handed to a proxy named in the environment.
	tr := &http.Transport{DisableCompression: true}
	if hc == nil {
		hc = &http.Client{}
	}
	switch t := hc.Transport.(type) {
	case nil:
	case *http.Transport:
		tr = t.Clone()
	default:
		return nil, fmt.Errorf("kubo: transport %T cannot be made proxy-free", t)
	}
	tr.Proxy = nil
	client := *hc
	client.Transport = tr
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{rpc: strings.TrimRight(rpcURL, "/"), token: token, http: &client}, nil
}

// readToken opens the token without following a symlink and checks the open
// handle, so the file checked is the file read.
func readToken(name string) (string, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", errors.New("kubo: RPC token must be a regular file, not a symlink")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 4096 {
		return "", errors.New("kubo: RPC token must be a private regular file of at most 4 KiB")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(raw) > 4096 {
		return "", errors.New("kubo: cannot read the RPC token")
	}
	token := strings.TrimSpace(string(raw))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("kubo: RPC token file is empty or malformed")
	}
	return token, nil
}

// Add streams parts to the node with the frozen nocopy query and returns the
// wrapping directory's CID once every part is accounted for.
func (c *Client) Add(ctx context.Context, parts []Part) (string, error) {
	return c.add(ctx, ipfsreference.AddQuery(), parts, true)
}

// AddCopy adds parts with the same parameters but stores their bytes, for the
// tiny files that must not be borrowed from another video's references.
func (c *Client) AddCopy(ctx context.Context, parts []Part) (string, error) {
	return c.add(ctx, strings.TrimPrefix(ipfsreference.AddQuery(), "nocopy=true&"), parts, false)
}

// segment is one path element Kubo's multipart parser passes through unchanged:
// it URL-unescapes filenames, so '%' and '+' are refused rather than escaped.
var segment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

func (c *Client) add(ctx context.Context, query string, parts []Part, nocopy bool) (string, error) {
	files, dirs := map[string]bool{}, map[string]bool{}
	for _, p := range parts {
		for _, s := range strings.Split(p.Name, "/") {
			if !segment.MatchString(s) {
				return "", fmt.Errorf("%w: name %q", ErrInvalidPart, p.Name)
			}
		}
		if files[p.Name] || p.Open == nil || strings.ContainsFunc(p.Abspath, unicode.IsControl) || (nocopy && p.Abspath == "") {
			return "", fmt.Errorf("%w: %q is duplicated or has no source", ErrInvalidPart, p.Name)
		}
		// The node fetches a nocopy Abspath on every read of that leaf, so only
		// the frozen origin route is accepted: never a filesystem path or
		// another host.
		if nocopy && ipfsreference.CheckOriginURL(p.Abspath) != nil {
			return "", fmt.Errorf("%w: %q has an Abspath outside the reference origin", ErrInvalidPart, p.Name)
		}
		files[p.Name] = true
		for d := path.Dir(p.Name); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	for d := range dirs {
		if files[d] {
			return "", fmt.Errorf("%w: %q is both a file and a directory", ErrInvalidPart, d)
		}
	}
	if len(files) == 0 {
		return "", fmt.Errorf("%w: no parts", ErrInvalidPart)
	}

	pr, pw := io.Pipe()
	form := multipart.NewWriter(pw)
	written := make(chan error, 1)
	go func() {
		err := writeParts(ctx, form, parts, nocopy)
		_ = pw.CloseWithError(err)
		written <- err
	}()
	root, seen := "", map[string]bool{}
	trailer, err := c.call(ctx, "add", query, pr, form.FormDataContentType(), func(raw json.RawMessage) error {
		var row struct{ Name, Hash, Message string }
		if json.Unmarshal(raw, &row) != nil || row.Message != "" || row.Hash == "" || root != "" {
			return ErrAddIncomplete
		}
		switch {
		case row.Name == "":
			root = row.Hash
		case files[row.Name] && !seen[row.Name]:
			seen[row.Name] = true
		case !dirs[row.Name]:
			return fmt.Errorf("%w: unexpected entry %q", ErrAddIncomplete, row.Name)
		}
		return nil
	})
	_ = pr.Close() // unblock the writer if Kubo stopped reading early
	if werr := <-written; err == nil && werr != nil {
		err = fmt.Errorf("kubo: stream parts: %w", werr)
	}
	switch {
	case err != nil:
		return "", err
	case trailer != "":
		return "", fmt.Errorf("%w: %s", ErrAddIncomplete, trailer)
	case !dagPB(root) || len(seen) != len(files):
		return "", fmt.Errorf("%w: no dag-pb root or %d of %d files", ErrAddIncomplete, len(seen), len(files))
	}
	return root, nil
}

func writeParts(ctx context.Context, form *multipart.Writer, parts []Part, nocopy bool) error {
	for _, p := range parts {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, p.Name))
		h.Set("Content-Type", "application/octet-stream")
		if nocopy {
			h.Set("Abspath", p.Abspath)
		}
		w, err := form.CreatePart(h)
		if err != nil {
			return err
		}
		src, err := p.Open(ctx)
		if err != nil {
			return fmt.Errorf("open %q: %w", p.Name, err)
		}
		_, err = io.Copy(w, src)
		_ = src.Close()
		if err != nil {
			return fmt.Errorf("read %q: %w", p.Name, err)
		}
	}
	return form.Close()
}

// PinAdd pins root recursively. PinRm removes that pin; it removes no blocks.
func (c *Client) PinAdd(ctx context.Context, root string) error { return c.pin(ctx, "pin/add", root) }
func (c *Client) PinRm(ctx context.Context, root string) error  { return c.pin(ctx, "pin/rm", root) }

func (c *Client) pin(ctx context.Context, command, root string) error {
	if err := ipfs.ValidateCID(root); err != nil {
		return err
	}
	return c.rows(ctx, command, "arg="+root+"&recursive=true", func(json.RawMessage) error { return nil })
}

// PinLs reports whether root is pinned recursively. Only type=recursive is
// asked: type=all walks every recursive pin's DAG to look for indirect pins.
// Only Kubo's "is not pinned" answer means false; any other failure is an
// error, because the enroller answers a missing pin by re-adding the video.
func (c *Client) PinLs(ctx context.Context, root string) (bool, error) {
	if err := ipfs.ValidateCID(root); err != nil {
		return false, err
	}
	pinned := false
	trailer, err := c.call(ctx, "pin/ls", "arg="+root+"&type=recursive", nil, "", func(raw json.RawMessage) error {
		var row struct {
			Keys map[string]struct{ Type string }
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		pinned = pinned || row.Keys[root].Type == "recursive"
		return nil
	})
	// A 200 must list the root as recursive. Anything else is an unexpected
	// answer, not "unpinned", which would send the enroller back to the bucket.
	if err == nil && trailer == "" && !pinned {
		err = errors.New("kubo: pin/ls answered without the recursive root")
	}
	var rpcErr *rpcError
	if errors.As(err, &rpcErr) && strings.Contains(rpcErr.message, "is not pinned") {
		return false, nil
	}
	if err == nil && trailer != "" {
		err = fmt.Errorf("kubo: pin/ls: %s", trailer)
	}
	return pinned, err
}

// rows is call for commands whose X-Stream-Error trailer is always a failure.
func (c *Client) rows(ctx context.Context, command, query string, each func(json.RawMessage) error) error {
	trailer, err := c.call(ctx, command, query, nil, "", each)
	if err == nil && trailer != "" {
		err = fmt.Errorf("kubo: %s: %s", command, trailer)
	}
	return err
}

type rpcError struct {
	command string
	status  int
	message string
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("kubo: %s returned HTTP %d: %s", e.command, e.status, e.message)
}

// call POSTs one RPC, hands each JSON row to each, and returns the
// X-Stream-Error trailer: Kubo reports a failure after a 200 has begun there,
// and Go fills the trailer only once the body is read to EOF.
func (c *Client) call(ctx context.Context, command, query string, body io.Reader, contentType string, each func(json.RawMessage) error) (string, error) {
	resp, err := c.open(ctx, command, query, body, contentType)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return "", fmt.Errorf("kubo: %s response: %w", command, err)
		}
		if err := each(raw); err != nil {
			return "", err
		}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return bounded(resp.Trailer.Get("X-Stream-Error")), nil
}

// open POSTs one RPC and returns its 200 response; the caller closes the body.
// Any other status is an *rpcError carrying Kubo's message.
func (c *Client) open(ctx context.Context, command, query string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rpc+"/api/v0/"+command+"?"+query, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kubo: %s: %w", command, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		var e struct{ Message string }
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = json.Unmarshal(bytes.TrimSpace(raw), &e)
		return nil, &rpcError{command, resp.StatusCode, bounded(e.Message)}
	}
	return resp, nil
}

func bounded(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// dagPB reports whether id is a valid sha2-256 dag-pb CIDv1: in base32 the
// bytes 0x01 0x70 0x12 0x20 spell "bafybei", where a raw leaf is "bafkrei".
// IsDagPB reports whether id is a CIDv1 dag-pb node (a directory or a file's
// internal node), the only kind the withdrawal walk may list links of: a raw
// leaf has none, and opening it reads the bucket.
func IsDagPB(id string) bool { return dagPB(id) }

func dagPB(id string) bool {
	return ipfs.ValidateCID(id) == nil && strings.HasPrefix(id, "bafybei")
}
