package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

func (s *databaseStore) importFiles(dir string) (int, error) {
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_RDWR, 0)
	if err != nil {
		return 0, fmt.Errorf("open legacy .lock (stop the old service and ensure its data directory exists): %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return 0, fmt.Errorf("legacy data directory is in use: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	value := defaultSettings()
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err == nil {
		if err := json.Unmarshal(data, &value); err != nil {
			return 0, fmt.Errorf("legacy settings: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	if err := value.validate(); err != nil {
		return 0, fmt.Errorf("legacy settings: %w", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var existing []byte
	var migrated bool
	if err := tx.QueryRow(`SELECT data, migrated FROM apaste_settings WHERE id=1 FOR UPDATE`).Scan(&existing, &migrated); err != nil {
		return 0, err
	}
	cfg, err := decodeSettings(existing)
	if err != nil {
		return 0, err
	}
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM apaste_pastes`).Scan(&count); err != nil {
		return 0, err
	}
	if migrated || count != 0 || cfg != defaultSettings() {
		return 0, errors.New("migration requires an empty, unmodified target database that has not already been imported")
	}
	count = 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".paste") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return 0, err
		}
		if !info.Mode().IsRegular() || info.Size() > 100<<20 {
			return 0, fmt.Errorf("invalid legacy paste file: %s", entry.Name())
		}
		b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return 0, err
		}
		var p paste
		if err := json.Unmarshal(b, &p); err != nil {
			return 0, fmt.Errorf("legacy paste %s: %w", entry.Name(), err)
		}
		if !idPattern.MatchString(p.ID) || entry.Name() != p.ID+".paste" || p.Size != int64(len(p.Text)) || p.Size < 1 || p.Size > 16<<20 || !utf8.ValidString(p.Text) || strings.ContainsRune(p.Text, 0) || !p.Expires.After(p.Created) || p.Created.UnixNano() < 0 || p.Expires.UnixNano() < 0 {
			return 0, fmt.Errorf("invalid legacy paste file: %s", entry.Name())
		}
		if _, err := tx.Exec(`INSERT INTO apaste_pastes (id,created_ns,expires_ns,size_bytes,quota_bytes,body) VALUES (?,?,?,?,?,?)`, p.ID, p.Created.UnixNano(), p.Expires.UnixNano(), p.Size, info.Size(), []byte(p.Text)); err != nil {
			return 0, fmt.Errorf("import paste %s: %w", p.ID, err)
		}
		count++
	}
	data, err = json.Marshal(value)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE apaste_settings SET data=?, migrated=TRUE WHERE id=1`, data); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}
