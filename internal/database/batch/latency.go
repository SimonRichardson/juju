// Copyright 2026 Canonical Ltd.
// Licensed under the AGPLv3, see LICENCE file for details.

package batch

import (
	"sync/atomic"
	"time"
)

// latencyEstimator tracks a rolling estimate of commit latency.
type latencyEstimator struct {
	valueNs atomic.Int64
	alpha   float64
}

func newLatencyEstimator(alpha float64, initial time.Duration) *latencyEstimator {
	e := &latencyEstimator{alpha: alpha}
	e.valueNs.Store(initial.Nanoseconds())
	return e
}

// Record updates the estimate with a new observed latency sample.
func (e *latencyEstimator) Record(d time.Duration) {
	sample := float64(d.Nanoseconds())
	for {
		old := e.valueNs.Load()
		updated := int64(e.alpha*sample + (1-e.alpha)*float64(old))
		if e.valueNs.CompareAndSwap(old, updated) {
			return
		}
	}
}

// Estimate returns the current latency estimate.
func (e *latencyEstimator) Estimate() time.Duration {
	return time.Duration(e.valueNs.Load())
}
