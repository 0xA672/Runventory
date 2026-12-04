// Package parallel holds the one bound on concurrent workers that retrieval and
// log scanning both apply.
package parallel

// Max is the ceiling Workers clamps to. It is exported so callers that size a
// resource by the same bound — the download transport's idle-connection pool,
// which must hold at least one connection per concurrent download to reuse them
// — stay in lockstep with --concurrency rather than hard-coding the number.
const Max = 8

// Workers clamps a requested worker count.
//
// It lives here, in a leaf package both callers can import, so --concurrency
// means exactly the same thing whether it is sizing log downloads or log scans.
// A floor of one keeps a caller that asked for nothing productive, and the
// ceiling is where more workers stop paying: retrieval saturates the network,
// scanning saturates memory bandwidth, and both already run far more work than
// cores' worth of latency.
func Workers(n int) int {
	const def = 4
	if n <= 0 {
		n = def
	}
	if n > Max {
		n = Max
	}
	if n < 1 {
		return 1
	}
	return n
}
