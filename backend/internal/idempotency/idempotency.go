// Package idempotency implements the Idempotency-Key claim/replay flow (plans/04).
// No database connection is held while waiting: the claim is its own statement, and the
// handler's business writes and the saved response commit in one short transaction.
package idempotency

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	ErrInProgress = errors.New("a request with this idempotency key is still in progress")
	ErrMismatch   = errors.New("idempotency key was used with a different request")
	ErrLockLost   = errors.New("idempotency lock was taken over by another request")
)

// Handler does the business writes inside tx and returns the response to save and replay.
// An error, or a 5xx code, rolls back and releases the claim so the client can retry at once.
type Handler func(ctx context.Context, tx *sql.Tx) (code int, body []byte, err error)

type Result struct {
	Code     int
	Body     []byte
	Replayed bool
}

type Store struct {
	pool        *sql.DB
	lockTimeout time.Duration
}

func NewStore(pool *sql.DB, lockTimeout time.Duration) *Store {
	return &Store{pool: pool, lockTimeout: lockTimeout}
}

func (s *Store) Do(ctx context.Context, scope, key, hash string, h Handler) (Result, error) {
	lockedAt, replay, err := s.acquire(ctx, scope, key, hash)
	if err != nil {
		return Result{}, err
	}
	if replay != nil {
		return *replay, nil
	}
	return s.handle(ctx, scope, key, lockedAt, h)
}

// acquire claims the key (or takes over a stale claim) and returns the lock time that proves
// ownership, or a saved response to replay.
func (s *Store) acquire(ctx context.Context, scope, key, hash string) (time.Time, *Result, error) {
	for range 3 {
		var lockedAt time.Time
		err := s.pool.QueryRowContext(ctx,
			`INSERT INTO idempotency_keys (scope, key, request_hash, locked_at) VALUES ($1, $2, $3, now())
			 ON CONFLICT DO NOTHING RETURNING locked_at`, scope, key, hash).Scan(&lockedAt)
		if err == nil {
			return lockedAt, nil, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil, err
		}

		var (
			storedHash string
			code       *int
			body       *string
			old        *time.Time
			stale      bool
		)
		err = s.pool.QueryRowContext(ctx,
			`SELECT request_hash, response_code, response_body::text, locked_at,
			        (locked_at IS NULL OR locked_at < now() - make_interval(secs => $3))
			 FROM idempotency_keys WHERE scope = $1 AND key = $2`,
			scope, key, s.lockTimeout.Seconds()).Scan(&storedHash, &code, &body, &old, &stale)
		if errors.Is(err, sql.ErrNoRows) {
			continue // released between our insert and select: claim again
		}
		if err != nil {
			return time.Time{}, nil, err
		}
		if storedHash != hash {
			return time.Time{}, nil, ErrMismatch
		}
		if code != nil {
			return time.Time{}, &Result{Code: *code, Body: []byte(*body), Replayed: true}, nil
		}
		if !stale {
			return time.Time{}, nil, ErrInProgress
		}
		// Stale lock: compare-and-swap so exactly one request takes over.
		err = s.pool.QueryRowContext(ctx,
			`UPDATE idempotency_keys SET locked_at = now()
			 WHERE scope = $1 AND key = $2 AND locked_at IS NOT DISTINCT FROM $3 AND response_code IS NULL
			 RETURNING locked_at`, scope, key, old).Scan(&lockedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil, ErrInProgress
		}
		if err != nil {
			return time.Time{}, nil, err
		}
		return lockedAt, nil, nil
	}
	return time.Time{}, nil, ErrInProgress
}

func (s *Store) handle(ctx context.Context, scope, key string, lockedAt time.Time, h Handler) (Result, error) {
	tx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		s.release(scope, key, lockedAt)
		return Result{}, err
	}
	defer tx.Rollback() // no-op after Commit

	code, body, err := h(ctx, tx)
	if err == nil && code >= 500 {
		err = fmt.Errorf("handler returned status %d", code)
	}
	if err == nil && !isJSONValue(body) {
		err = errors.New("handler response body is not a non-null JSON value")
	}
	if err != nil {
		tx.Rollback()
		s.release(scope, key, lockedAt)
		return Result{}, err
	}

	// Only the current lock holder may save; a request whose lock was taken over must not commit.
	var saved string
	err = tx.QueryRowContext(ctx,
		`UPDATE idempotency_keys SET response_code = $3, response_body = $4::jsonb
		 WHERE scope = $1 AND key = $2 AND response_code IS NULL AND locked_at = $5
		 RETURNING response_body::text`, scope, key, code, string(body), lockedAt).Scan(&saved)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, ErrLockLost
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		s.release(scope, key, lockedAt)
		return Result{}, err
	}
	return Result{Code: code, Body: []byte(saved)}, nil
}

// release deletes our unfinished claim so a retry can start immediately.
func (s *Store) release(scope, key string, lockedAt time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Best effort: if this fails, the stale lock is taken over after its timeout.
	_, _ = s.pool.ExecContext(ctx,
		`DELETE FROM idempotency_keys WHERE scope = $1 AND key = $2 AND response_code IS NULL AND locked_at = $3`,
		scope, key, lockedAt)
}

// DeleteExpired removes keys older than maxAge.
func (s *Store) DeleteExpired(ctx context.Context, maxAge time.Duration) (int64, error) {
	res, err := s.pool.ExecContext(ctx,
		`DELETE FROM idempotency_keys WHERE created_at < now() - make_interval(secs => $1)`, maxAge.Seconds())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RunCleanup deletes expired keys every interval until ctx ends.
func (s *Store) RunCleanup(ctx context.Context, every, maxAge time.Duration, onErr func(error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.DeleteExpired(ctx, maxAge); err != nil && onErr != nil {
				onErr(err)
			}
		}
	}
}

func isJSONValue(b []byte) bool {
	var v any
	return json.Unmarshal(b, &v) == nil && v != nil
}
