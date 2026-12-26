package kubo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/vidra/vidra-core/internal/ipfs"
)

// ErrBlockNotFound means the node does not hold the block Links asked for.
var ErrBlockNotFound = errors.New("kubo: the node does not hold the block")

// maxNodeBytes bounds one dag-pb block. Kubo's own limit for a block is 2 MiB.
const maxNodeBytes = 2 << 20

var cidBase32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Links lists the direct links of one dag-pb node, in block order, by reading
// that one block (block/get) and decoding it here. A raw leaf is refused:
// opening it reads the bucket.
//
// Kubo's refs is deliberately not used. It fetches every child it prints
// (core/commands/refs.go, "ensures printed refs are always fetched"), so on a
// node that stores URL references it reads each raw leaf back through the
// origin, and once a video is withdrawn the origin refuses those reads and the
// listing fails for good: no withdrawal could finish (found against 0.43.2).
func (c *Client) Links(ctx context.Context, node string) ([]string, error) {
	if !dagPB(node) {
		return nil, fmt.Errorf("kubo: links are only read from dag-pb nodes, not %q", node)
	}
	id, err := cidBase32.DecodeString(node[1:])
	if err != nil {
		return nil, err
	}
	resp, err := c.open(ctx, "block/get", "arg="+node+"&offline=true", nil, "")
	var rpcErr *rpcError
	if errors.As(err, &rpcErr) {
		// Kubo names the missing block by its multihash, as a raw CID.
		asRaw := "b" + cidBase32.EncodeToString(append([]byte{0x01, 0x55}, id[2:]...))
		for _, name := range []string{node, asRaw} {
			if strings.HasSuffix(rpcErr.message, "could not find "+name) {
				return nil, fmt.Errorf("%w: %w", ErrBlockNotFound, err)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	block, err := io.ReadAll(io.LimitReader(resp.Body, maxNodeBytes+1))
	if err != nil {
		return nil, fmt.Errorf("kubo: block/get: %w", err)
	}
	// The answer must be the block that was asked for: these links name what a
	// withdrawal removes.
	if sum := sha256.Sum256(block); len(block) > maxNodeBytes || !bytes.Equal(sum[:], id[4:]) {
		return nil, fmt.Errorf("kubo: block/get did not answer with block %s", node)
	}
	return pbLinks(block)
}

// pbLinks decodes the links of a dag-pb node: PBNode field 2, each a PBLink
// whose field 1 is the linked block's CID in binary.
func pbLinks(block []byte) ([]string, error) {
	var links []string
	for len(block) > 0 {
		field, link, rest, err := pbField(block)
		if err != nil {
			return nil, err
		}
		if block = rest; field != 2 {
			continue // the node's own data
		}
		var hash []byte
		for len(link) > 0 {
			var f int
			var v []byte
			if f, v, link, err = pbField(link); err != nil {
				return nil, err
			}
			if f == 1 {
				hash = v
			}
		}
		id := "b" + cidBase32.EncodeToString(hash)
		if err := ipfs.ValidateCID(id); err != nil {
			return nil, fmt.Errorf("kubo: a dag-pb link is not a CID this node holds: %w", err)
		}
		links = append(links, id)
	}
	return links, nil
}

// pbField reads one protobuf field: dag-pb has only length-delimited fields
// and one varint (a link's size), whose value is not needed.
func pbField(b []byte) (field int, value, rest []byte, err error) {
	key, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, nil, nil, errors.New("kubo: malformed dag-pb node")
	}
	b = b[n:]
	size, n := binary.Uvarint(b)
	switch {
	case n <= 0:
	case key&7 == 0:
		return int(key >> 3), nil, b[n:], nil
	case key&7 == 2 && size <= uint64(len(b)-n):
		return int(key >> 3), b[n : n+int(size)], b[n+int(size):], nil
	}
	return 0, nil, nil, errors.New("kubo: malformed dag-pb node")
}
