package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
)

type databaseStore struct {
	db *sql.DB
}

func openDatabase(dsn string) (*databaseStore, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, errors.New("invalid APASTE_DB_DSN")
	}
	if cfg.DBName == "" || cfg.User == "" {
		return nil, errors.New("APASTE_DB_DSN must specify a database and user")
	}
	if cfg.Net != "unix" {
		host, _, err := net.SplitHostPort(cfg.Addr)
		if err != nil {
			return nil, errors.New("invalid MariaDB host and port")
		}
		ip, ipErr := netip.ParseAddr(host)
		if (ipErr != nil || !ip.IsLoopback()) && cfg.TLSConfig != "true" {
			return nil, errors.New("remote MariaDB connections require tls=true in APASTE_DB_DSN")
		}
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 30 * time.Second
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = 30 * time.Second
	}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, errors.New("invalid MariaDB connection configuration")
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	s := &databaseStore{db: db}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to MariaDB: %w", err)
	}
	statements := []string{
		`CREATE TABLE IF NOT EXISTS apaste_settings (id TINYINT PRIMARY KEY, data TEXT NOT NULL, migrated BOOLEAN NOT NULL DEFAULT FALSE) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS apaste_admin (id TINYINT PRIMARY KEY, password_hash VARCHAR(255) NOT NULL) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS apaste_pastes (id VARCHAR(24) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY, created_ns BIGINT NOT NULL, expires_ns BIGINT NOT NULL, size_bytes BIGINT NOT NULL, quota_bytes BIGINT NOT NULL, body LONGBLOB NOT NULL, INDEX (expires_ns), INDEX (created_ns)) ENGINE=InnoDB`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			return nil, fmt.Errorf("initialise MariaDB schema: %w", err)
		}
	}
	defaults, err := json.Marshal(defaultSettings())
	if err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`INSERT IGNORE INTO apaste_settings (id, data) VALUES (1, ?)`, defaults); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialise settings: %w", err)
	}
	if _, err := s.settingsSnapshot(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func decodeSettings(data []byte) (settings, error) {
	var value settings
	if err := json.Unmarshal(data, &value); err != nil {
		return value, fmt.Errorf("decode settings: %w", err)
	}
	if err := value.validate(); err != nil {
		return value, fmt.Errorf("invalid stored settings: %w", err)
	}
	return value, nil
}

func (s *databaseStore) settingsSnapshot() (settings, error) {
	var data []byte
	if err := s.db.QueryRow(`SELECT data FROM apaste_settings WHERE id=1`).Scan(&data); err != nil {
		return settings{}, err
	}
	return decodeSettings(data)
}

func (s *databaseStore) saveSettings(value settings) error {
	if err := value.validate(); err != nil {
		return &publicError{400, err.Error()}
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE apaste_settings SET data=? WHERE id=1`, data)
	return err
}

func (s *databaseStore) create(text string) (paste, error) {
	if len(text) == 0 || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return paste{}, &publicError{400, "Provide non-empty UTF-8 text without NUL bytes."}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return paste{}, err
	}
	defer tx.Rollback()
	var data []byte
	if err := tx.QueryRow(`SELECT data FROM apaste_settings WHERE id=1 FOR UPDATE`).Scan(&data); err != nil {
		return paste{}, err
	}
	cfg, err := decodeSettings(data)
	if err != nil {
		return paste{}, err
	}
	if !cfg.UploadsEnabled {
		return paste{}, &publicError{503, "Uploads are temporarily paused."}
	}
	if int64(len(text)) > cfg.MaxPasteBytes {
		return paste{}, &publicError{413, "Paste exceeds the configured size limit."}
	}
	var count int
	var used int64
	if err := tx.QueryRow(`SELECT COUNT(*), COALESCE(SUM(quota_bytes),0) FROM apaste_pastes`).Scan(&count, &used); err != nil {
		return paste{}, err
	}
	if count >= cfg.MaxPastes {
		return paste{}, &publicError{507, "Storage quota reached. Please try again later."}
	}
	now := time.Now().UTC()
	p := paste{Created: now, Expires: now.Add(time.Duration(cfg.ExpiryHours) * time.Hour), Size: int64(len(text)), Text: text}
	for range 16 {
		p.ID, err = randomPasteID()
		if err != nil {
			return paste{}, err
		}
		encoded, err := json.Marshal(p)
		if err != nil {
			return paste{}, err
		}
		p.DiskSize = int64(len(encoded)) + 1
		if p.DiskSize > cfg.MaxStorageBytes-used {
			return paste{}, &publicError{507, "Storage quota reached. Please try again later."}
		}
		_, err = tx.Exec(`INSERT INTO apaste_pastes (id, created_ns, expires_ns, size_bytes, quota_bytes, body) VALUES (?,?,?,?,?,?)`,
			p.ID, p.Created.UnixNano(), p.Expires.UnixNano(), p.Size, p.DiskSize, []byte(p.Text))
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			continue
		}
		if err != nil {
			return paste{}, err
		}
		if err := tx.Commit(); err != nil {
			return paste{}, err
		}
		return p, nil
	}
	return paste{}, errors.New("could not allocate an unused paste ID")
}

func (s *databaseStore) get(id string) (paste, error) {
	var p paste
	var created, expires int64
	var body []byte
	err := s.db.QueryRow(`SELECT id, created_ns, expires_ns, size_bytes, quota_bytes, body FROM apaste_pastes WHERE id=? AND expires_ns>?`, id, time.Now().UnixNano()).
		Scan(&p.ID, &created, &expires, &p.Size, &p.DiskSize, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return paste{}, os.ErrNotExist
	}
	if err != nil {
		return paste{}, err
	}
	p.Created, p.Expires, p.Text = time.Unix(0, created).UTC(), time.Unix(0, expires).UTC(), string(body)
	return p, nil
}

func (s *databaseStore) delete(id string) error {
	result, err := s.db.Exec(`DELETE FROM apaste_pastes WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return os.ErrNotExist
	}
	return nil
}

func (s *databaseStore) cleanup(now time.Time) error {
	_, err := s.db.Exec(`DELETE FROM apaste_pastes WHERE expires_ns<=?`, now.UnixNano())
	return err
}

func (s *databaseStore) listPastes(page int) ([]paste, int, int64, error) {
	var count int
	var size int64
	if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(quota_bytes),0) FROM apaste_pastes`).Scan(&count, &size); err != nil {
		return nil, 0, 0, err
	}
	rows, err := s.db.Query(`SELECT id, created_ns, expires_ns, size_bytes, quota_bytes FROM apaste_pastes ORDER BY created_ns DESC LIMIT 50 OFFSET ?`, page*50)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	var items []paste
	for rows.Next() {
		var p paste
		var created, expires int64
		if err := rows.Scan(&p.ID, &created, &expires, &p.Size, &p.DiskSize); err != nil {
			return nil, 0, 0, err
		}
		p.Created, p.Expires = time.Unix(0, created).UTC(), time.Unix(0, expires).UTC()
		items = append(items, p)
	}
	return items, count, size, rows.Err()
}

func (s *databaseStore) adminPassword() (string, error) {
	var hash string
	err := s.db.QueryRow(`SELECT password_hash FROM apaste_admin WHERE id=1`).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return hash, err
}

func (s *databaseStore) createAdmin(hash string) error {
	_, err := s.db.Exec(`INSERT INTO apaste_admin (id, password_hash) VALUES (1,?)`, hash)
	return err
}

func (s *databaseStore) changeAdmin(old, next string) (bool, error) {
	result, err := s.db.Exec(`UPDATE apaste_admin SET password_hash=? WHERE id=1 AND BINARY password_hash=BINARY ?`, next, old)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
