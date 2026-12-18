// Copyright 2026 Canonical Ltd.
// Licensed under the AGPLv3, see LICENCE file for details.

package batch

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxVirtualConns = 16
	internalTimeout = 30 * time.Second
)

var errManagerClosed = fmt.Errorf("batch: manager closed: %w", driver.ErrBadConn)

// batch represents the outcome of one outer transaction flush.
type batch struct {
	done chan struct{}
	once sync.Once
	err  error
}

func newBatch() *batch {
	return &batch{done: make(chan struct{})}
}

func (b *batch) complete(err error) {
	b.once.Do(func() {
		b.err = err
		close(b.done)
	})
}

func (b *batch) wait() error {
	<-b.done
	return b.err
}

// Manager owns the batch transaction state over a caller-provided *sql.DB.
// It borrows a *sql.Conn from that pool for each batch, starts it with
// BEGIN IMMEDIATE, and exposes a virtual *sql.DB whose transactions are
// savepoints inside that outer transaction.
type Manager struct {
	pool      *sql.DB
	cfg       Config
	estimator *latencyEstimator
	db        *sql.DB

	mu       sync.Mutex
	current  *session
	opening  bool
	openedCh chan struct{}
	closed   bool

	commits atomic.Uint64
}

// NewManager creates a batch manager over pool. The pool is still used
// directly by the caller for normal transactions; the manager borrows an outer
// transaction from it only while a batch is active.
func NewManager(pool *sql.DB, cfg Config) (*Manager, error) {
	if pool == nil {
		return nil, errors.New("batch: nil pool")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	m := &Manager{
		pool:      pool,
		cfg:       cfg,
		estimator: newLatencyEstimator(cfg.EWMAAlpha, cfg.InitialLatency),
	}
	m.db = sql.OpenDB(&connector{m: m})
	m.db.SetMaxOpenConns(maxVirtualConns)
	m.db.SetMaxIdleConns(maxVirtualConns)
	return m, nil
}

// DB returns the virtual database used for batched transactions.
func (m *Manager) DB() *sql.DB {
	return m.db
}

// Close invalidates the current batch and releases the borrowed outer
// transaction. In-flight inner transactions fail and callers retry according
// to the normal retry policy.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	sess := m.current
	m.current = nil
	ch := m.openedCh
	m.mu.Unlock()

	if ch != nil {
		<-ch
	}
	if sess != nil {
		return sess.shutdown()
	}
	return nil
}

func (m *Manager) acquire(ctx context.Context) (*session, error) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errManagerClosed
		}
		if m.current != nil {
			s := m.current
			m.mu.Unlock()
			return s, nil
		}
		if m.opening {
			ch := m.openedCh
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ch:
				continue
			}
		}

		m.opening = true
		ch := make(chan struct{})
		m.openedCh = ch
		m.mu.Unlock()

		sess, err := m.openSession(ctx)

		m.mu.Lock()
		if err == nil && m.closed {
			m.mu.Unlock()
			sess.abortUnpublished()
			err = errManagerClosed
			m.mu.Lock()
		}
		m.opening = false
		close(ch)
		m.openedCh = nil
		if err == nil {
			m.current = sess
		}
		m.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return sess, nil
	}
}

// acquireLocked returns a live session with its token held. If a session
// closes between selection and locking (for example the flush timer finishing
// just before we take the token), it transparently retries with a new session.
func (m *Manager) acquireLocked(ctx context.Context) (*session, error) {
	for {
		s, err := m.acquire(ctx)
		if err != nil {
			return nil, err
		}
		if err := s.lock(ctx); err != nil {
			if errors.Is(err, driver.ErrBadConn) {
				continue
			}
			return nil, err
		}
		if s.closed.Load() {
			s.unlock()
			continue
		}
		return s, nil
	}
}

func (m *Manager) openSession(ctx context.Context) (*session, error) {
	conn, err := m.pool.Conn(ctx)
	if err != nil {
		return nil, err
	}

	// The outer transaction is deliberately not tied to the caller context:
	// one caller cancelling must not roll back the whole batch. Manager.Close
	// cancels this context to abort a stuck batch.
	beginCtx, beginCancel := context.WithTimeout(context.Background(), internalTimeout)
	_, err = conn.ExecContext(beginCtx, "BEGIN IMMEDIATE")
	beginCancel()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	sess := &session{
		m:          m,
		conn:       conn,
		token:      make(chan struct{}, 1),
		saveptName: fmt.Sprintf("sp_%016x", rand.Uint64()),
		stmts:      make(map[string]*sql.Stmt),
		timerStop:  make(chan struct{}),
	}
	sess.token <- struct{}{}

	prepare := func(query string) (*sql.Stmt, error) {
		opCtx, opCancel := context.WithTimeout(context.Background(), internalTimeout)
		defer opCancel()
		return conn.PrepareContext(opCtx, query)
	}
	if sess.stmtSavepoint, err = prepare("SAVEPOINT " + sess.saveptName); err != nil {
		sess.abortUnpublished()
		return nil, err
	}
	if sess.stmtRelease, err = prepare("RELEASE SAVEPOINT " + sess.saveptName); err != nil {
		sess.abortUnpublished()
		return nil, err
	}
	if sess.stmtRollbackTo, err = prepare("ROLLBACK TO SAVEPOINT " + sess.saveptName); err != nil {
		sess.abortUnpublished()
		return nil, err
	}
	return sess, nil
}

func (m *Manager) detach(s *session) {
	m.mu.Lock()
	if m.current == s {
		m.current = nil
	}
	m.mu.Unlock()
}

type session struct {
	m    *Manager
	conn *sql.Conn

	// token is a capacity-one channel used as a mutex. Holding it serialises
	// all access to conn and to the session fields below.
	token chan struct{}

	closed  atomic.Bool
	failErr error // protected by token

	saveptName     string
	stmtSavepoint  *sql.Stmt
	stmtRelease    *sql.Stmt
	stmtRollbackTo *sql.Stmt
	stmts          map[string]*sql.Stmt // protected by token
	current        *batch               // protected by token
	timerStarted   bool                 // protected by token
	timerStop      chan struct{}
	timerStopOnce  sync.Once
}

func (s *session) lock(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	select {
	case <-s.token:
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.closed.Load() {
		s.token <- struct{}{}
		return driver.ErrBadConn
	}
	return nil
}

func (s *session) unlock() {
	s.token <- struct{}{}
}

func (s *session) stopTimer() {
	s.timerStopOnce.Do(func() {
		close(s.timerStop)
	})
}

func (s *session) errorLocked() error {
	if s.failErr != nil {
		return s.failErr
	}
	return driver.ErrBadConn
}

func (s *session) markWorkLocked() {
	if s.current == nil {
		s.current = newBatch()
	}
}

// startFlushTimerLocked starts the flush timer for the current batch once its
// work is ready to commit. Callers must hold the session token. Starting the
// timer when the first transaction finishes (rather than when it begins)
// means the full flush window is available to transactions queued behind it,
// instead of being consumed by the first transaction's own execution time.
func (s *session) startFlushTimerLocked() {
	if s.current == nil || s.timerStarted || s.closed.Load() {
		return
	}
	s.timerStarted = true
	b := s.current
	wait := time.Duration(float64(s.m.estimator.Estimate()) * s.m.cfg.TargetLatencyDrop)
	if wait < 0 {
		wait = 0
	}
	go func() {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
			s.commitBatch(b)
		case <-s.timerStop:
		}
	}()
}

func (s *session) commitBatch(b *batch) {
	if err := s.lock(context.Background()); err != nil {
		b.complete(err)
		return
	}
	if s.closed.Load() {
		err := s.errorLocked()
		s.unlock()
		b.complete(err)
		return
	}
	if s.current != b {
		s.unlock()
		b.complete(errors.New("batch: unexpected batch state"))
		return
	}
	s.current = nil
	s.stopTimer()

	commitCtx, commitCancel := s.internalContext()
	start := time.Now()
	_, err := s.conn.ExecContext(commitCtx, "COMMIT")
	commitCancel()
	if err == nil {
		s.m.estimator.Record(time.Since(start))
		s.m.commits.Add(1)
		s.closed.Store(true)
		s.m.detach(s)
		s.closeStatementsLocked()
		_ = s.conn.Close()
	} else {
		s.closed.Store(true)
		s.failErr = err
		s.m.detach(s)
		_ = s.rollbackConnection()
		s.closeStatementsLocked()
		_ = s.conn.Close()
	}
	s.unlock()
	b.complete(err)
}

// abortLocked marks the session dead, rolls back the outer transaction and
// closes the pooled connection. The caller must hold the token and unlock it.
func (s *session) abortLocked(err error) (*batch, error) {
	if s.closed.Swap(true) {
		return nil, nil
	}
	s.failErr = err
	s.stopTimer()
	b := s.current
	s.current = nil
	s.m.detach(s)
	rbErr := s.rollbackConnection()
	s.closeStatementsLocked()
	connErr := s.conn.Close()
	if errors.Is(connErr, sql.ErrTxDone) {
		connErr = nil
	}
	return b, errors.Join(rbErr, connErr)
}

func (s *session) abortAndCompleteLocked(err error) {
	b, _ := s.abortLocked(err)
	if b != nil {
		b.complete(err)
	}
}

// rollbackConnection issues ROLLBACK on the pinned connection. It is used
// after a failed COMMIT and when aborting a session.
func (s *session) rollbackConnection() error {
	ctx, cancel := s.internalContext()
	defer cancel()
	_, err := s.conn.ExecContext(ctx, "ROLLBACK")
	return err
}

func (s *session) closeStatementsLocked() {
	for _, st := range []*sql.Stmt{s.stmtSavepoint, s.stmtRelease, s.stmtRollbackTo} {
		if st != nil {
			_ = st.Close()
		}
	}
	s.stmtSavepoint = nil
	s.stmtRelease = nil
	s.stmtRollbackTo = nil
	for query, st := range s.stmts {
		_ = st.Close()
		delete(s.stmts, query)
	}
}

func (s *session) abortUnpublished() {
	if s.closed.Swap(true) {
		return
	}
	s.stopTimer()
	_ = s.rollbackConnection()
	s.closeStatementsLocked()
	_ = s.conn.Close()
}

func (s *session) shutdown() error {
	if s.closed.Load() {
		return nil
	}
	if err := s.lock(context.Background()); err != nil {
		if errors.Is(err, driver.ErrBadConn) {
			return nil
		}
		return err
	}
	defer s.unlock()
	if s.closed.Load() {
		return nil
	}
	b, rbErr := s.abortLocked(errManagerClosed)
	if b != nil {
		b.complete(errManagerClosed)
	}
	return rbErr
}

func (s *session) internalContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), internalTimeout)
}

func (s *session) beginInner(ctx context.Context) error {
	_, err := s.stmtSavepoint.ExecContext(ctx)
	return err
}

func (s *session) commitInner() error {
	ctx, cancel := s.internalContext()
	defer cancel()
	_, err := s.stmtRelease.ExecContext(ctx)
	return err
}

func (s *session) rollbackInner() error {
	ctx, cancel := s.internalContext()
	defer cancel()
	return s.rollbackToLocked(ctx)
}

func (s *session) rollbackToLocked(ctx context.Context) error {
	if _, err := s.stmtRollbackTo.ExecContext(ctx); err != nil {
		return err
	}
	return nil
}

func (s *session) statementLocked(ctx context.Context, query string) (*sql.Stmt, error) {
	if st, ok := s.stmts[query]; ok {
		return st, nil
	}
	st, err := s.conn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	s.stmts[query] = st
	return st, nil
}

func (s *session) execLocked(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	st, err := s.statementLocked(ctx, query)
	if err != nil {
		return nil, err
	}
	return st.ExecContext(ctx, namedValuesToAny(args)...)
}

func (s *session) queryLocked(ctx context.Context, query string, args []driver.NamedValue) (*sql.Rows, error) {
	st, err := s.statementLocked(ctx, query)
	if err != nil {
		return nil, err
	}
	return st.QueryContext(ctx, namedValuesToAny(args)...)
}

func isFatalError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, sql.ErrTxDone)
}

// ---------------------------------------------------------------------------
// Virtual driver
// ---------------------------------------------------------------------------

type connector struct {
	m *Manager
}

func (c *connector) Connect(context.Context) (driver.Conn, error) {
	return &virtualConn{m: c.m}, nil
}

func (c *connector) Driver() driver.Driver {
	return virtualDriver{}
}

type virtualDriver struct{}

func (virtualDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("batch: virtual driver cannot be opened directly")
}

type virtualConn struct {
	m *Manager

	closed   atomic.Bool
	txActive bool
	sess     *session
}

func (c *virtualConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *virtualConn) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	return &virtualStmt{conn: c, query: query}, nil
}

func (c *virtualConn) Close() error {
	c.closed.Store(true)
	return nil
}

func (c *virtualConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *virtualConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	if c.txActive {
		return nil, errors.New("batch: nested transactions are not supported")
	}
	if opts.ReadOnly || opts.Isolation != driver.IsolationLevel(0) {
		return nil, errors.New("batch: only default read-write transactions are supported")
	}
	sess, err := c.m.acquireLocked(ctx)
	if err != nil {
		return nil, err
	}
	if err := sess.beginInner(ctx); err != nil {
		sess.abortAndCompleteLocked(err)
		sess.unlock()
		return nil, err
	}
	sess.markWorkLocked()
	c.txActive = true
	c.sess = sess
	return &virtualTx{conn: c, sess: sess}, nil
}

func (c *virtualConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, driver.ErrSkip
}

func (c *virtualConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, driver.ErrSkip
}

type virtualTx struct {
	conn *virtualConn
	sess *session
}

func (t *virtualTx) Commit() error {
	c, s := t.conn, t.sess
	if !c.txActive || c.sess != s {
		return driver.ErrBadConn
	}
	if s.closed.Load() {
		err := s.errorLocked()
		c.txActive = false
		c.sess = nil
		s.unlock()
		return err
	}
	if err := s.commitInner(); err != nil {
		s.abortAndCompleteLocked(err)
		s.unlock()
		c.txActive = false
		c.sess = nil
		return err
	}
	b := s.current
	s.startFlushTimerLocked()
	c.txActive = false
	c.sess = nil
	s.unlock()
	if b == nil {
		return nil
	}
	return b.wait()
}

func (t *virtualTx) Rollback() error {
	c, s := t.conn, t.sess
	if !c.txActive || c.sess != s {
		return nil
	}
	defer func() {
		c.txActive = false
		c.sess = nil
		s.unlock()
	}()
	if s.closed.Load() {
		return nil
	}
	if err := s.rollbackInner(); err != nil {
		s.abortAndCompleteLocked(err)
		return err
	}
	if err := s.commitInner(); err != nil {
		s.abortAndCompleteLocked(err)
		return err
	}
	s.startFlushTimerLocked()
	return nil
}

type virtualStmt struct {
	conn  *virtualConn
	query string
}

func (s *virtualStmt) Close() error {
	return nil
}

func (s *virtualStmt) NumInput() int {
	return -1
}

func (s *virtualStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamed(args))
}

func (s *virtualStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *virtualStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	c := s.conn
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	if c.txActive {
		sess := c.sess
		if sess.closed.Load() {
			return nil, sess.errorLocked()
		}
		res, err := sess.execLocked(ctx, s.query, args)
		if err != nil && isFatalError(err) {
			sess.abortAndCompleteLocked(err)
		}
		return res, err
	}

	sess, err := c.m.acquireLocked(ctx)
	if err != nil {
		return nil, err
	}
	sess.markWorkLocked()
	res, err := sess.execLocked(ctx, s.query, args)
	if err != nil {
		if isFatalError(err) {
			sess.abortAndCompleteLocked(err)
		}
		sess.startFlushTimerLocked()
		sess.unlock()
		return nil, err
	}
	b := sess.current
	sess.startFlushTimerLocked()
	sess.unlock()
	if b == nil {
		return res, nil
	}
	if err := b.wait(); err != nil {
		return nil, err
	}
	return res, nil
}

func (s *virtualStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	c := s.conn
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	if c.txActive {
		sess := c.sess
		if sess.closed.Load() {
			return nil, sess.errorLocked()
		}
		rows, err := sess.queryLocked(ctx, s.query, args)
		if err != nil {
			if isFatalError(err) {
				sess.abortAndCompleteLocked(err)
			}
			return nil, err
		}
		return newRowsAdapter(rows)
	}

	sess, err := c.m.acquireLocked(ctx)
	if err != nil {
		return nil, err
	}
	sess.markWorkLocked()
	rows, err := sess.queryLocked(ctx, s.query, args)
	if err != nil {
		if isFatalError(err) {
			sess.abortAndCompleteLocked(err)
		}
		sess.startFlushTimerLocked()
		sess.unlock()
		return nil, err
	}
	adapter, err := newRowsAdapter(rows)
	if err != nil {
		sess.startFlushTimerLocked()
		sess.unlock()
		return nil, err
	}
	b := sess.current
	sess.startFlushTimerLocked()
	return &ownedRows{rowsAdapter: adapter, sess: sess, batch: b}, nil
}

func valuesToNamed(vals []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(vals))
	for i, v := range vals {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return named
}

func namedValuesToAny(args []driver.NamedValue) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = a.Value
	}
	return out
}

type rowsAdapter struct {
	rows *sql.Rows
	cols []string
}

func newRowsAdapter(rows *sql.Rows) (*rowsAdapter, error) {
	cols, err := rows.Columns()
	if err != nil {
		_ = rows.Close()
		return nil, err
	}
	return &rowsAdapter{rows: rows, cols: cols}, nil
}

func (r *rowsAdapter) Columns() []string {
	return r.cols
}

func (r *rowsAdapter) Close() error {
	return r.rows.Close()
}

func (r *rowsAdapter) Next(dest []driver.Value) error {
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	vals := make([]any, len(dest))
	ptrs := make([]any, len(dest))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := r.rows.Scan(ptrs...); err != nil {
		return err
	}
	for i := range dest {
		dest[i] = vals[i]
	}
	return nil
}

// ownedRows is used for a query outside an inner transaction. It owns the
// session token until the rows are closed, and reports any outer commit error
// when closed.
type ownedRows struct {
	*rowsAdapter
	sess  *session
	batch *batch
	once  sync.Once
	err   error
}

func (r *ownedRows) Close() error {
	r.once.Do(func() {
		closeErr := r.rowsAdapter.Close()
		r.sess.unlock()
		if closeErr != nil {
			r.err = closeErr
			return
		}
		if r.batch != nil {
			r.err = r.batch.wait()
		}
	})
	return r.err
}
