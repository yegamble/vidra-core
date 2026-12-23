package video

// CountCap is how many rows a public feed or search counts before it stops
// looking. Counting every match costs in proportion to the corpus on every
// request (measured on 2M videos: ~110 ms for the signed-in feed, ~600 ms for
// a common search word), to print a number nobody reads digit by digit.
const CountCap = 10_000

// Total is how many rows match a feed or search request. Up to CountCap it is
// exact. Past it LowerBound is set and Rows is a floor: at least that many
// match. Rows is always greater than offset + the page's length while more
// rows remain, however deep the page, so paging on that comparison still works.
type Total struct {
	Rows       int64
	LowerBound bool
}

// countStop is where a count for the page at offset stops: one row past the
// largest total it may report, which is what tells "exactly that many" from "at
// least". That total is CountCap, or for a page near or beyond it one row more
// than the page's end, so the count still answers whether another page exists.
func countStop(limit, offset int32) *int64 {
	stop := max(CountCap, int64(offset)+int64(limit)+1) + 1
	return &stop
}

// totalFrom reads the result of a count that stopped at stop.
func totalFrom(n int64, stop *int64) Total {
	if n >= *stop {
		return Total{Rows: *stop - 1, LowerBound: true}
	}
	return Total{Rows: n}
}
