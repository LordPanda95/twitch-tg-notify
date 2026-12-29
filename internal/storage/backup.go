package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const (
	prefixDaily     = "bot-"
	prefixMigration = "pre-migration-"
	backupSuffix    = ".db"
	keepBackups     = 7
)

// Backup makes a consistent copy of the database and keeps the last 7 copies.
func (s *Store) Backup(ctx context.Context) error {
	if err := s.backup(ctx, prefixDaily); err != nil {
		return fmt.Errorf("backup database: %w", err)
	}
	return s.SetAppState(ctx, domain.StateLastBackupAt, s.now().UTC().Format("2006-01-02T15:04:05Z"))
}

func (s *Store) backup(ctx context.Context, prefix string) error {
	if s.backupDir == "" {
		return errors.New("backup directory is not set")
	}
	if err := os.MkdirAll(s.backupDir, 0o700); err != nil {
		return fmt.Errorf("create backup directory: %w", err)
	}
	name := filepath.Join(s.backupDir, prefix+s.now().UTC().Format("20060102-150405.000")+backupSuffix)
	tmp := name + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove unfinished copy: %w", err)
	}
	// An empty private file is accepted by VACUUM INTO and fixes the permissions.
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600) // #nosec G304 -- path comes from the configuration
	if err != nil {
		return fmt.Errorf("create copy: %w", err)
	}
	defer func() { _ = f.Close(); _ = os.Remove(tmp) }()
	if _, err := s.write.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		return fmt.Errorf("vacuum into: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync copy: %w", err)
	}
	if err := os.Rename(tmp, name); err != nil {
		return fmt.Errorf("finish copy: %w", err)
	}
	return s.rotate(prefix)
}

func (s *Store) rotate(prefix string) error {
	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		return fmt.Errorf("list copies: %w", err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && strings.HasSuffix(e.Name(), backupSuffix) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	for len(names) > keepBackups {
		if err := os.Remove(filepath.Join(s.backupDir, names[0])); err != nil {
			return fmt.Errorf("remove old copy: %w", err)
		}
		names = names[1:]
	}
	return nil
}
