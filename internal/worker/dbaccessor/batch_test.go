// Copyright 2026 Canonical Ltd.
// Licensed under the AGPLv3, see LICENCE file for details.

package dbaccessor

import (
	"context"
	"database/sql"

	"github.com/canonical/gomock/gomock"
	"github.com/juju/tc"
	"github.com/juju/worker/v5/workertest"

	coredatabase "github.com/juju/juju/core/database"
)

func (s *trackedDBWorkerSuite) TestWorkerBatchableStdTxn(c *tc.C) {
	defer s.setupMocks(c).Finish()

	s.expectClock()
	defer s.expectTimer(0)()

	s.dbApp.EXPECT().Open(gomock.Any(), "controller").Return(s.DB(), nil)

	w, err := s.newTrackedDBWorker(c, defaultPingDBFunc)
	c.Assert(err, tc.ErrorIsNil)
	defer workertest.CleanKill(c, w)

	ctx := coredatabase.WithBatchable(c.Context())
	err = w.StdTxn(ctx, func(ctx context.Context, tx *sql.Tx) error {
		c.Check(coredatabase.IsBatchable(ctx), tc.IsFalse)

		var n int
		if err := tx.QueryRowContext(ctx, "SELECT 1").Scan(&n); err != nil {
			return err
		}
		c.Check(n, tc.Equals, 1)

		// A nested transaction inside a batchable callback must not inherit the
		// batch marker, otherwise it would deadlock on the same batch token.
		return w.StdTxn(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var nested int
			return tx.QueryRowContext(ctx, "SELECT 1").Scan(&nested)
		})
	})
	c.Assert(err, tc.ErrorIsNil)

	var n int
	err = w.StdTxn(c.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT 1").Scan(&n)
	})
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(n, tc.Equals, 1)
}
