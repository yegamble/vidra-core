package kubo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"github.com/vidra/vidra-core/internal/ipfs"
)

// The withdrawal calls (spec §0.4: withdrawal removes the blocks, not only
// the pin). None of them walks a DAG: the sweep calls Refs one dag-pb node
// at a time and never opens a raw leaf.
//
// Each is sent with Kubo's global offline option, so a block missing from the
// node fails at once ("ipld: could not find <cid>") instead of waiting on a
// network fetch that, with routing off, can only time out. In v0.43.0 refs and
// block/rm honour it (cmdenv.GetApi); filestore/ls reads only the local
// filestore and ignores it.

// FilestoreEntry is one row of filestore/ls: where the node reads a block.
type FilestoreEntry struct {
	Key      string
	FilePath string
	Offset   uint64
	Size     uint64
	Status   int
	ErrorMsg string
}

// Refs lists the direct links of one dag-pb node. There is deliberately no
// recursive form, and a raw leaf is refused: opening it reads the bucket.
func (c *Client) Refs(ctx context.Context, node string) ([]string, error) {
	if !dagPB(node) {
		return nil, fmt.Errorf("kubo: refs is only for dag-pb nodes, not %q", node)
	}
	var refs []string
	err := c.rows(ctx, "refs", "arg="+node+"&offline=true", func(raw json.RawMessage) error {
		var row struct{ Ref, Err string }
		if err := json.Unmarshal(raw, &row); err != nil || row.Err != "" {
			return fmt.Errorf("kubo: refs row: %v %s", err, row.Err)
		}
		refs = append(refs, row.Ref)
		return nil
	})
	return refs, err
}

// BlockRm removes blocks without force and returns those the node refused,
// with its reason (for example, still pinned by another root).
func (c *Client) BlockRm(ctx context.Context, cids []string) (map[string]string, error) {
	q, requested := url.Values{}, map[string]bool{}
	for _, id := range cids {
		if err := ipfs.ValidateCID(id); err != nil {
			return nil, err
		}
		q.Add("arg", id)
		requested[id] = true
	}
	if len(cids) == 0 {
		return nil, errors.New("kubo: block/rm needs at least one CID")
	}
	q.Set("offline", "true")
	refused, seen := map[string]string{}, map[string]bool{}
	trailer, err := c.call(ctx, "block/rm", q.Encode(), nil, "", func(raw json.RawMessage) error {
		var row struct{ Hash, Error string }
		if err := json.Unmarshal(raw, &row); err != nil || !requested[row.Hash] || seen[row.Hash] {
			return fmt.Errorf("kubo: block/rm reported an unrequested or repeated block: %v", err)
		}
		seen[row.Hash] = true
		if row.Error != "" {
			refused[row.Hash] = row.Error
		}
		return nil
	})
	switch {
	case err != nil:
		return nil, err
	case trailer != "" && len(refused) == 0:
		return nil, fmt.Errorf("kubo: block/rm: %s", trailer)
	}
	for _, id := range cids {
		if !seen[id] {
			return nil, fmt.Errorf("kubo: block/rm did not report %s", id)
		}
	}
	return refused, nil
}

// FilestoreLs reports where the node reads one block from. It always takes an
// argument: without one it lists every reference on the node.
func (c *Client) FilestoreLs(ctx context.Context, id string) ([]FilestoreEntry, error) {
	if err := ipfs.ValidateCID(id); err != nil {
		return nil, err
	}
	var entries []FilestoreEntry
	err := c.rows(ctx, "filestore/ls", "arg="+id+"&offline=true", func(raw json.RawMessage) error {
		var row struct {
			FilestoreEntry
			Key struct {
				CID string `json:"/"`
			}
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		row.FilestoreEntry.Key = row.Key.CID
		entries = append(entries, row.FilestoreEntry)
		return nil
	})
	return entries, err
}
