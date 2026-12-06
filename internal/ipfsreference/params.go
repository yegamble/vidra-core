// Package ipfsreference holds the parameters frozen for the reference IPFS
// node (spec 2026-09-20-ipfs-reference-pinning-design.md §0.5).
//
// Changing any value here after the first catalogue enrolment changes the root
// CID of every video for the same bytes, so the whole catalogue would have to be
// re-read from the bucket and re-added. They live in exactly one place so that
// every component imports them instead of keeping a copy.
//
// Only the already-ruled add parameters are here; the origin URL form and the
// oid derivation are frozen too but land with their own owner answer.
package ipfsreference

import "strconv"

const (
	// ChunkSize is the fixed-size chunker's block size: 1 MiB.
	ChunkSize = 1 << 20
	// Chunker is ChunkSize in Kubo's chunker syntax.
	Chunker = "size-1048576"
	// CIDVersion is the CID version of every block and root.
	CIDVersion = 1
	// RawLeaves stores file data as raw (codec 0x55) leaves.
	RawLeaves = true
	// WrapWithDirectory adds a playback tree as one wrapping directory, so a
	// video has a single root.
	WrapWithDirectory = true
)

// AddQuery is the exact /api/v0/add query string of a catalogue enrolment:
// nocopy (the node keeps a URL reference instead of the bytes), no pin (the
// enroller pins only after checking the root), and no progress rows.
func AddQuery() string {
	return "nocopy=true&pin=false&cid-version=" + strconv.Itoa(CIDVersion) +
		"&raw-leaves=" + strconv.FormatBool(RawLeaves) +
		"&chunker=" + Chunker +
		"&wrap-with-directory=" + strconv.FormatBool(WrapWithDirectory) +
		"&progress=false"
}
