// Copyright 2026 Canonical Ltd.
// Licensed under the AGPLv3, see LICENCE file for details.

package batch

import (
	"fmt"
	"time"
)

// Config controls the write batching behaviour.
type Config struct {
	// TargetLatencyDrop is the fraction of the estimated commit latency to
	// wait before flushing a batch. Must be in [0, 1).
	TargetLatencyDrop float64

	// EWMAAlpha is the smoothing factor for the commit-latency estimator.
	// Must be in (0, 1].
	EWMAAlpha float64

	// InitialLatency seeds the EWMA before any real commits are observed.
	// Must be > 0.
	InitialLatency time.Duration
}

// validate checks that the configuration is usable.
func (c Config) validate() error {
	if c.TargetLatencyDrop < 0 || c.TargetLatencyDrop >= 1 {
		return fmt.Errorf("batch: TargetLatencyDrop must be in [0, 1), got %v", c.TargetLatencyDrop)
	}
	if c.EWMAAlpha <= 0 || c.EWMAAlpha > 1 {
		return fmt.Errorf("batch: EWMAAlpha must be in (0, 1], got %v", c.EWMAAlpha)
	}
	if c.InitialLatency <= 0 {
		return fmt.Errorf("batch: InitialLatency must be > 0, got %v", c.InitialLatency)
	}
	return nil
}
