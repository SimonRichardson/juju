// Copyright 2026 Canonical Ltd.
// Licensed under the AGPLv3, see LICENCE file for details.

package batch

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	stdtesting "testing"
	"time"

	"github.com/canonical/sqlair"
	"github.com/juju/tc"
	_ "github.com/mattn/go-sqlite3"
)

type managerSuite struct{}

func TestManagerSuite(t *stdtesting.T) {
	tc.Run(t, &managerSuite{})
}

func (s *managerSuite) newPool(c *tc.C) *sql.DB {
	path := filepath.Join(c.MkDir(), "test.db")
	dsn := fmt.Sprintf("file:%s?_foreign_keys=1&_journal_mode=WAL&_busy_timeout=5000", path)
	db, err := sql.Open("sqlite3", dsn)
	c.Assert(err, tc.ErrorIsNil)
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)
	c.Cleanup(func() { _ = db.Close() })
	return db
}

func (s *managerSuite) newManager(c *tc.C, pool *sql.DB, initial time.Duration) *Manager {
	mgr, err := NewManager(pool, Config{
		TargetLatencyDrop: 0.5,
		EWMAAlpha:         0.5,
		InitialLatency:    initial,
	})
	c.Assert(err, tc.ErrorIsNil)
	c.Cleanup(func() {
		_ = mgr.Close()
		_ = mgr.DB().Close()
	})
	return mgr
}

func (s *managerSuite) setupItems(c *tc.C, pool *sql.DB) {
	_, err := pool.Exec("CREATE TABLE items (id INTEGER PRIMARY KEY)")
	c.Assert(err, tc.ErrorIsNil)
}

func (s *managerSuite) TestConcurrentTransactionsShareBatch(c *tc.C) {
	pool := s.newPool(c)
	s.setupItems(c, pool)
	mgr := s.newManager(c, pool, 200*time.Millisecond)
	db := mgr.DB()

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := range 3 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tx, err := db.BeginTx(c.Context(), nil)
			if err != nil {
				errs <- err
				return
			}
			if _, err := tx.ExecContext(c.Context(), "INSERT INTO items (id) VALUES (?)", id); err != nil {
				_ = tx.Rollback()
				errs <- err
				return
			}
			errs <- tx.Commit()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		c.Assert(err, tc.ErrorIsNil)
	}

	c.Assert(mgr.commits.Load(), tc.Equals, uint64(1))
	var count int
	err := pool.QueryRow("SELECT COUNT(*) FROM items").Scan(&count)
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(count, tc.Equals, 3)
}

func (s *managerSuite) TestRollbackIsolatesInnerTransaction(c *tc.C) {
	pool := s.newPool(c)
	s.setupItems(c, pool)
	mgr := s.newManager(c, pool, 300*time.Millisecond)
	db := mgr.DB()

	tx1, err := db.BeginTx(c.Context(), nil)
	c.Assert(err, tc.ErrorIsNil)
	_, err = tx1.ExecContext(c.Context(), "INSERT INTO items (id) VALUES (?)", 1)
	c.Assert(err, tc.ErrorIsNil)

	commitErr := make(chan error, 1)
	go func() {
		commitErr <- tx1.Commit()
	}()

	tx2, err := db.BeginTx(c.Context(), nil)
	c.Assert(err, tc.ErrorIsNil)
	_, err = tx2.ExecContext(c.Context(), "INSERT INTO items (id) VALUES (?)", 2)
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(tx2.Rollback(), tc.ErrorIsNil)

	c.Assert(<-commitErr, tc.ErrorIsNil)

	var ids []int
	rows, err := pool.Query("SELECT id FROM items ORDER BY id")
	c.Assert(err, tc.ErrorIsNil)
	defer rows.Close()
	for rows.Next() {
		var id int
		c.Assert(rows.Scan(&id), tc.ErrorIsNil)
		ids = append(ids, id)
	}
	c.Assert(rows.Err(), tc.ErrorIsNil)
	c.Assert(ids, tc.DeepEquals, []int{1})
}

func (s *managerSuite) TestTimerStartsWhenFirstTransactionCommits(c *tc.C) {
	pool := s.newPool(c)
	s.setupItems(c, pool)
	// With a 20ms initial latency and 0.5 drop, the flush window is 10ms.
	mgr := s.newManager(c, pool, 20*time.Millisecond)
	db := mgr.DB()

	tx1, err := db.BeginTx(c.Context(), nil)
	c.Assert(err, tc.ErrorIsNil)

	// tx2 queues behind tx1's token after the old implementation's 10ms
	// timer would already have fired, while tx1 is still executing.
	tx2Done := make(chan error, 1)
	go func() {
		tx2, err := db.BeginTx(c.Context(), nil)
		if err != nil {
			tx2Done <- err
			return
		}
		if _, err := tx2.ExecContext(c.Context(), "INSERT INTO items (id) VALUES (?)", 2); err != nil {
			_ = tx2.Rollback()
			tx2Done <- err
			return
		}
		tx2Done <- tx2.Commit()
	}()

	time.Sleep(20 * time.Millisecond)
	_, err = tx1.ExecContext(c.Context(), "INSERT INTO items (id) VALUES (?)", 1)
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(tx1.Commit(), tc.ErrorIsNil)
	c.Assert(<-tx2Done, tc.ErrorIsNil)

	c.Assert(mgr.commits.Load(), tc.Equals, uint64(1))
	var count int
	err = pool.QueryRow("SELECT COUNT(*) FROM items").Scan(&count)
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(count, tc.Equals, 2)
}

func (s *managerSuite) TestPendingBatchNotVisibleOnNormalPool(c *tc.C) {
	pool := s.newPool(c)
	s.setupItems(c, pool)
	mgr := s.newManager(c, pool, 300*time.Millisecond)
	db := mgr.DB()

	tx, err := db.BeginTx(c.Context(), nil)
	c.Assert(err, tc.ErrorIsNil)
	_, err = tx.ExecContext(c.Context(), "INSERT INTO items (id) VALUES (?)", 1)
	c.Assert(err, tc.ErrorIsNil)

	commitErr := make(chan error, 1)
	go func() {
		commitErr <- tx.Commit()
	}()

	var count int
	err = pool.QueryRow("SELECT COUNT(*) FROM items").Scan(&count)
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(count, tc.Equals, 0)

	c.Assert(<-commitErr, tc.ErrorIsNil)

	err = pool.QueryRow("SELECT COUNT(*) FROM items").Scan(&count)
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(count, tc.Equals, 1)
}

func (s *managerSuite) TestDeferredCommitFailureReconnects(c *tc.C) {
	pool := s.newPool(c)
	_, err := pool.Exec(`
CREATE TABLE parent (id INTEGER PRIMARY KEY);
CREATE TABLE child (
    pid INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED
);`)
	c.Assert(err, tc.ErrorIsNil)
	mgr := s.newManager(c, pool, 5*time.Millisecond)
	db := mgr.DB()

	tx, err := db.BeginTx(c.Context(), nil)
	c.Assert(err, tc.ErrorIsNil)
	_, err = tx.ExecContext(c.Context(), "INSERT INTO child (pid) VALUES (999)")
	c.Assert(err, tc.ErrorIsNil)
	err = tx.Commit()
	c.Assert(err, tc.ErrorMatches, `.*FOREIGN KEY constraint failed.*`)

	// A failed outer commit must release/invalidate the session. The next
	// transaction has to obtain a clean outer transaction from the pool.
	tx, err = db.BeginTx(c.Context(), nil)
	c.Assert(err, tc.ErrorIsNil)
	_, err = tx.ExecContext(c.Context(), "INSERT INTO parent (id) VALUES (1)")
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(tx.Commit(), tc.ErrorIsNil)

	var count int
	err = pool.QueryRow("SELECT COUNT(*) FROM parent").Scan(&count)
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(count, tc.Equals, 1)
}

func (s *managerSuite) TestSQLairTransaction(c *tc.C) {
	pool := s.newPool(c)
	s.setupItems(c, pool)
	mgr := s.newManager(c, pool, 10*time.Millisecond)
	db := sqlair.NewDB(mgr.DB())

	type item struct {
		ID int `db:"id"`
	}
	insertStmt, err := sqlair.Prepare("INSERT INTO items (id) VALUES ($item.id)", item{})
	c.Assert(err, tc.ErrorIsNil)
	selectStmt, err := sqlair.Prepare("SELECT &item.id FROM items WHERE id = $item.id", item{})
	c.Assert(err, tc.ErrorIsNil)

	ctx := context.Background()
	tx, err := db.Begin(ctx, nil)
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(tx.Query(ctx, insertStmt, item{ID: 42}).Run(), tc.ErrorIsNil)
	c.Assert(tx.Commit(), tc.ErrorIsNil)

	var got item
	err = db.Query(ctx, selectStmt, item{ID: 42}).Get(&got)
	c.Assert(err, tc.ErrorIsNil)
	c.Assert(got.ID, tc.Equals, 42)
}
