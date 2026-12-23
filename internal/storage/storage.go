// Package storage keeps the data in SQLite: migrations, encryption and backups.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite" // database driver

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/migrations"
)

const (
	// Fixed width keeps text comparison of times correct.
	timeLayout  = "2006-01-02 15:04:05.000"
	readerConns = 4
)

// Options configures the storage.
type Options struct {
	Path      string
	BackupDir string
	// Key is the 32-byte key for tokens.
	Key []byte
	// Now is replaced in tests, time.Now by default.
	Now func() time.Time
}

// Store implements every storage interface of the domain package.
type Store struct {
	// write has a single connection, so writes never compete with each other.
	write     *sql.DB
	read      *sql.DB
	box       *box
	now       func() time.Time
	backupDir string
}

var (
	_ domain.ProfileStore  = (*Store)(nil)
	_ domain.MemberStore   = (*Store)(nil)
	_ domain.LoginStore    = (*Store)(nil)
	_ domain.DonattyStore  = (*Store)(nil)
	_ domain.StreamStore   = (*Store)(nil)
	_ domain.OperatorStore = (*Store)(nil)
	_ domain.Backuper      = (*Store)(nil)
)

// Open opens the database, makes a copy if the schema is about to change and
// applies migrations.
func Open(ctx context.Context, opts Options) (*Store, error) {
	return open(ctx, opts, migrations.FS)
}

func open(ctx context.Context, opts Options, schema fs.FS) (_ *Store, err error) {
	b, err := newBox(opts.Key)
	if err != nil {
		return nil, err
	}
	s := &Store{box: b, now: opts.Now, backupDir: opts.BackupDir}
	if s.now == nil {
		s.now = time.Now
	}
	if err := os.MkdirAll(filepath.Dir(opts.Path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	defer func() {
		if err != nil {
			_ = s.Close()
		}
	}()
	if s.write, err = sql.Open("sqlite", dsn(opts.Path, false)); err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	s.write.SetMaxOpenConns(1)
	if err := checkPragmas(ctx, s.write); err != nil {
		return nil, err
	}
	if err := s.migrate(ctx, schema); err != nil {
		return nil, err
	}
	if s.read, err = sql.Open("sqlite", dsn(opts.Path, true)); err != nil {
		return nil, fmt.Errorf("open database for reading: %w", err)
	}
	s.read.SetMaxOpenConns(readerConns)
	if err := s.read.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("open database for reading: %w", err)
	}
	return s, nil
}

func dsn(path string, readOnly bool) string {
	q := url.Values{"_txlock": {"immediate"}}
	q["_pragma"] = []string{"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(ON)"}
	if readOnly {
		q.Set("_txlock", "deferred")
		q.Add("_pragma", "query_only(ON)")
	}
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + q.Encode()
}

func checkPragmas(ctx context.Context, db *sql.DB) error {
	var journal string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
		return fmt.Errorf("read journal mode: %w", err)
	}
	if journal != "wal" {
		return fmt.Errorf("journal mode is %q, want wal", journal)
	}
	var synchronous, foreignKeys int
	if err := db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		return fmt.Errorf("read synchronous mode: %w", err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		return fmt.Errorf("read foreign keys mode: %w", err)
	}
	if synchronous != 2 || foreignKeys != 1 {
		return errors.New("database safety settings were not applied")
	}
	return nil
}

func (s *Store) migrate(ctx context.Context, schema fs.FS) error {
	// Checked before goose creates its own table.
	var tables int
	if err := s.write.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table'").Scan(&tables); err != nil {
		return fmt.Errorf("inspect database: %w", err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, s.write, schema)
	if err != nil {
		return fmt.Errorf("prepare migrations: %w", err)
	}
	pending, err := p.HasPending(ctx)
	if err != nil {
		return fmt.Errorf("check migrations: %w", err)
	}
	if !pending {
		return nil
	}
	if tables > 0 {
		if err := s.backup(ctx, prefixMigration); err != nil {
			return fmt.Errorf("backup before migration: %w", err)
		}
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error {
	var errs []error
	if s.read != nil {
		errs = append(errs, s.read.Close())
	}
	if s.write != nil {
		errs = append(errs, s.write.Close())
	}
	return errors.Join(errs...)
}

// tx runs fn in a write transaction.
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// execRows runs a statement and returns the number of changed rows.
func execRows(ctx context.Context, db execer, query string, args ...any) (int64, error) {
	res, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("execute statement: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count changed rows: %w", err)
	}
	return n, nil
}

// execOne requires the statement to change a row.
func execOne(ctx context.Context, db execer, query string, args ...any) error {
	n, err := execRows(ctx, db, query, args...)
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ErrNotFound
	}
	return err
}

func (s *Store) ids(ctx context.Context, query string, args ...any) (_ []int64, err error) {
	rows, err := s.read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query ids: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan id: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read ids: %w", err)
	}
	return out, nil
}

func ts(t time.Time) string { return t.UTC().Format(timeLayout) }

func tsNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ts(t)
}

func strNull(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func intNull(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func utc(t sql.NullTime) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time.UTC()
}
