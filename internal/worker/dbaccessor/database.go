// Copyright 2026 Canonical Ltd.
// Licensed under the AGPLv3, see LICENCE file for details.

package dbaccessor

import (
	"context"
	"database/sql"
	"time"

	"github.com/canonical/sqlair"

	coredatabase "github.com/juju/juju/core/database"
	"github.com/juju/juju/internal/database/batch"
)

// Fixed spike parameters for write batching.
const (
	batchTargetLatencyDrop = 0.1
	batchEWMAAlpha         = 0.5
	batchInitialLatency    = 5 * time.Millisecond
)

// trackedDatabase owns the normal sqlair handle and the virtual batch handle
// over the same underlying *sql.DB pool.
type trackedDatabase struct {
	normal   *sqlair.DB
	batch    *sqlair.DB
	batchMgr *batch.Manager
}

func newDatabase(pool *sql.DB) (*trackedDatabase, error) {
	mgr, err := batch.NewManager(pool, batch.Config{
		TargetLatencyDrop: batchTargetLatencyDrop,
		EWMAAlpha:         batchEWMAAlpha,
		InitialLatency:    batchInitialLatency,
	})
	if err != nil {
		return nil, err
	}
	return &trackedDatabase{
		normal:   sqlair.NewDB(pool),
		batch:    sqlair.NewDB(mgr.DB()),
		batchMgr: mgr,
	}, nil
}

// dbFor returns the database handle selected by the context marker.
func (d *trackedDatabase) dbFor(ctx context.Context) *sqlair.DB {
	if coredatabase.IsBatchable(ctx) {
		return d.batch
	}
	return d.normal
}

// normalDB returns the normal database pool used for health checks and
// connection lifecycle management.
func (d *trackedDatabase) normalDB() *sql.DB {
	return d.normal.PlainDB()
}

func (d *trackedDatabase) Close() error {
	if d.batchMgr != nil {
		_ = d.batchMgr.Close()
	}
	if d.batch != nil {
		_ = d.batch.PlainDB().Close()
	}
	if d.normal != nil {
		return d.normal.PlainDB().Close()
	}
	return nil
}
