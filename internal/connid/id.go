// Package connid assigns process-local identifiers to established connections.
package connid

import "sync/atomic"

var sequence atomic.Uint64

func Next() uint64 { return sequence.Add(1) }
