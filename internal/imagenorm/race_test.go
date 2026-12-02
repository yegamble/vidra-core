//go:build race

package imagenorm

// The race runtime's instrumentation makes the same code allocate noticeably
// more (measured up to ~1.35x), so the allocation-vs-weight check allows more
// slack there and covers only the worst class; the plain `go test` run holds
// the real 1.25x line.
const (
	allocSlack = 1.6
	raceBuild  = true
)
