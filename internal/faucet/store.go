package faucet

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	// Register pure-Go SQLite database/sql driver.
	_ "modernc.org/sqlite"
)

const (
	storeDirPerm                 = 0o700
	storeDBFilename              = "faucet.db"
	sqliteMaxConns               = 1
	expiredCooldownSweepInterval = time.Hour
	storeWriteTimeout            = 5 * time.Second
)

const schemaSQL = `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = FULL;
PRAGMA busy_timeout = 5000;

CREATE TABLE IF NOT EXISTS cooldowns (
	subject_key TEXT PRIMARY KEY,
	expires_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cooldowns_expires_at ON cooldowns(expires_at);

CREATE TABLE IF NOT EXISTS claims (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	tx_hash    TEXT NOT NULL,
	address    TEXT NOT NULL,
	amount_wei TEXT NOT NULL,
	source     TEXT NOT NULL,
	subject    TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_claims_address ON claims(address);
CREATE INDEX IF NOT EXISTS idx_claims_created_at ON claims(created_at);
`

type Store struct {
	mu        sync.Mutex
	db        *sql.DB
	now       func() time.Time
	nextSweep time.Time
}

type Reservation struct {
	Keys      []string
	ExpiresAt time.Time
}

type ClaimRecord struct {
	TxHash    string
	Address   string
	AmountWei string
	Source    string
	Subject   string
	CreatedAt time.Time
}

func OpenStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, storeDirPerm); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dataDir, storeDBFilename)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}

	db.SetMaxOpenConns(sqliteMaxConns)
	db.SetMaxIdleConns(sqliteMaxConns)

	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize sqlite schema: %w", err)
	}

	return &Store{
		db:  db,
		now: time.Now,
	}, nil
}

func (s *Store) SetClock(nowFn func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.now = nowFn
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var one int

	return s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
}

func (s *Store) Remaining(ctx context.Context, keys []string) (time.Duration, error) {
	unique := uniqueKeys(keys)
	if len(unique) == 0 {
		return 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()

	return s.remainingLocked(ctx, s.db, unique, now)
}

func (s *Store) Reserve(ctx context.Context, keys []string, ttl time.Duration) (Reservation, time.Duration, error) {
	unique := uniqueKeys(keys)
	if len(unique) == 0 || ttl <= 0 {
		return Reservation{}, 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Reservation{}, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if !now.Before(s.nextSweep) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM cooldowns WHERE expires_at <= ?", now.UnixNano()); err != nil {
			return Reservation{}, 0, err
		}

		s.nextSweep = now.Add(expiredCooldownSweepInterval)
	}

	wait, err := s.remainingLocked(ctx, tx, unique, now)
	if err != nil || wait > 0 {
		return Reservation{}, wait, err
	}

	expiresAt := now.Add(ttl).UTC()
	expNano := expiresAt.UnixNano()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO cooldowns (subject_key, expires_at) VALUES (?, ?)
		ON CONFLICT(subject_key) DO UPDATE SET expires_at = excluded.expires_at
	`)

	if err != nil {
		return Reservation{}, 0, err
	}
	defer stmt.Close()

	for _, key := range unique {
		if _, err := stmt.ExecContext(ctx, key, expNano); err != nil {
			return Reservation{}, 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return Reservation{}, 0, err
	}

	return Reservation{Keys: unique, ExpiresAt: expiresAt}, 0, nil
}

func (s *Store) Release(ctx context.Context, r Reservation) error {
	if len(r.Keys) == 0 {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeWriteTimeout)
	defer cancel()

	tx, err := s.db.BeginTx(relCtx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	expNano := r.ExpiresAt.UnixNano()
	stmt, err := tx.PrepareContext(relCtx, "DELETE FROM cooldowns WHERE subject_key = ? AND expires_at = ?")
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, key := range r.Keys {
		if _, err := stmt.ExecContext(relCtx, key, expNano); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *Store) RecordClaim(ctx context.Context, rec ClaimRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	createdAt := rec.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.now()
	}

	recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeWriteTimeout)
	defer cancel()

	_, err := s.db.ExecContext(
		recCtx,
		`INSERT INTO claims (tx_hash, address, amount_wei, source, subject, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		rec.TxHash, rec.Address, rec.AmountWei, rec.Source, rec.Subject, createdAt.UTC().UnixNano(),
	)

	return err
}

func (s *Store) CountClaims(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var count int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM claims").Scan(&count); err != nil {
		return 0, err
	}

	return count, nil
}

// LatestClaimTx returns the most recent recorded transaction hash for the exact same
// recipient address, source, and claimant subject since the given timestamp.
func (s *Store) LatestClaimTx(ctx context.Context, address, source, subject string, since time.Time) (string, error) {
	if address == "" || source == "" || subject == "" {
		return "", nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var txHash string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT tx_hash FROM claims WHERE address = ? AND source = ? AND subject = ? AND created_at >= ? ORDER BY id DESC LIMIT 1`,
		address, source, subject, since.UTC().UnixNano(),
	).Scan(&txHash)

	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}

	return txHash, nil
}

type queryRowContext interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) remainingLocked(ctx context.Context, q queryRowContext, keys []string, now time.Time) (time.Duration, error) {
	placeholders := make([]string, len(keys))
	args := make([]any, 0, len(keys)+1)
	for i, k := range keys {
		placeholders[i] = "?"
		args = append(args, k)
	}

	nowNano := now.UnixNano()
	args = append(args, nowNano)

	query := fmt.Sprintf(
		"SELECT COALESCE(MAX(expires_at), 0) FROM cooldowns WHERE subject_key IN (%s) AND expires_at > ?",
		strings.Join(placeholders, ","),
	)

	var maxExpiry int64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&maxExpiry); err != nil {
		return 0, err
	}
	if maxExpiry > nowNano {
		return time.Duration(maxExpiry - nowNano), nil
	}

	return 0, nil
}

func uniqueKeys(keys []string) []string {
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))

	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}

		if _, ok := seen[k]; ok {
			continue
		}

		seen[k] = struct{}{}
		out = append(out, k)
	}

	return out
}
