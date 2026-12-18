package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type config struct {
	PublicURL, HTTPAddr, TCPAddr, DatabaseDSN, APIToken string
	TrustedProxies                                      []netip.Prefix
	MaxConnections                                      int
	IdleTimeout, UploadTimeout                          time.Duration
}

func env(key, fallback string) string {
	if value, ok := os.LookupEnv("APASTE_" + key); ok {
		return value
	}
	return fallback
}

func loadConfig() (config, error) {
	c := config{
		PublicURL: strings.TrimRight(env("PUBLIC_URL", "https://paste.awarner.co.uk"), "/"),
		HTTPAddr:  env("HTTP_ADDR", "127.0.0.1:8080"), TCPAddr: env("TCP_ADDR", ":9999"),
		DatabaseDSN: env("DB_DSN", ""),
		APIToken:    env("API_TOKEN", ""),
	}
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return c, errors.New("APASTE_PUBLIC_URL must be an http(s) origin without a path, credentials, query or fragment")
	}
	if _, _, err := net.SplitHostPort(c.TCPAddr); err != nil {
		return c, fmt.Errorf("APASTE_TCP_ADDR: %w", err)
	}
	if c.DatabaseDSN == "" {
		return c, errors.New("APASTE_DB_DSN is required")
	}
	if c.APIToken != "" && !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(c.APIToken) {
		return c, errors.New("APASTE_API_TOKEN must be 64 lowercase hexadecimal characters generated using a cryptographically secure random source")
	}
	c.MaxConnections, err = strconv.Atoi(env("MAX_CONNECTIONS", "64"))
	if err != nil || c.MaxConnections < 1 || c.MaxConnections > 1024 {
		return c, errors.New("APASTE_MAX_CONNECTIONS must be between 1 and 1024")
	}
	c.IdleTimeout, err = time.ParseDuration(env("IDLE_TIMEOUT", "3s"))
	if err != nil || c.IdleTimeout < time.Second || c.IdleTimeout > 30*time.Second {
		return c, errors.New("APASTE_IDLE_TIMEOUT must be between 1s and 30s")
	}
	c.UploadTimeout, err = time.ParseDuration(env("UPLOAD_TIMEOUT", "30s"))
	if err != nil || c.UploadTimeout < c.IdleTimeout || c.UploadTimeout > 2*time.Minute {
		return c, errors.New("APASTE_UPLOAD_TIMEOUT must be at least IDLE_TIMEOUT and at most 2m")
	}
	for _, value := range strings.Split(env("TRUSTED_PROXIES", ""), ",") {
		if strings.TrimSpace(value) == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil {
			return c, fmt.Errorf("APASTE_TRUSTED_PROXIES: %w", err)
		}
		c.TrustedProxies = append(c.TrustedProxies, prefix)
	}
	return c, nil
}

type settings struct {
	Name             string `json:"name"`
	Welcome          string `json:"welcome"`
	Accent           string `json:"accent"`
	UploadsEnabled   bool   `json:"uploads_enabled"`
	MaxPasteBytes    int64  `json:"max_paste_bytes"`
	MaxStorageBytes  int64  `json:"max_storage_bytes"`
	MaxPastes        int    `json:"max_pastes"`
	ExpiryHours      int    `json:"expiry_hours"`
	UploadsPerMinute int    `json:"uploads_per_minute"`
}

func defaultSettings() settings {
	return settings{
		Name: "aPaste", Welcome: "A small home for your code, logs and terminal output.",
		Accent: "#89b4fa", UploadsEnabled: true, MaxPasteBytes: 1 << 20,
		MaxStorageBytes: 1 << 30, MaxPastes: 10000, ExpiryHours: 168, UploadsPerMinute: 10,
	}
}

var colourPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
var idPattern = regexp.MustCompile(`^([A-Za-z0-9]{6}|[0-9a-f]{24})$`)

func (s settings) validate() error {
	if len(strings.TrimSpace(s.Name)) == 0 || len(s.Name) > 80 || len(s.Welcome) > 500 || !colourPattern.MatchString(s.Accent) {
		return errors.New("use a site name of 1-80 bytes, welcome text up to 500 bytes, and a six-digit hex colour")
	}
	if s.MaxPasteBytes < 1 || s.MaxPasteBytes > 16<<20 || s.MaxStorageBytes < s.MaxPasteBytes || s.MaxStorageBytes > 1<<40 {
		return errors.New("paste limit must be 1-16777216 bytes; storage must be at least one paste and at most 1 TiB")
	}
	if s.MaxPastes < 1 || s.MaxPastes > 100000 || s.ExpiryHours < 1 || s.ExpiryHours > 8760 || s.UploadsPerMinute < 1 || s.UploadsPerMinute > 1000 {
		return errors.New("paste count must be 1-100000, expiry 1-8760 hours, and upload rate 1-1000 per minute")
	}
	return nil
}

func randomHex(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func randomPasteID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	var id [6]byte
	limit := big.NewInt(int64(len(alphabet)))
	for i := range id {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		id[i] = alphabet[n.Int64()]
	}
	return string(id[:]), nil
}

func passwordHash(password string) (string, error) {
	if len(password) < 14 || len(password) > 1024 {
		return "", errors.New("admin password must be 14-1024 bytes")
	}
	salt, err := randomHex(16)
	if err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, []byte(salt), 600000, 32)
	if err != nil {
		return "", err
	}
	return "pbkdf2-sha256$600000$" + salt + "$" + hex.EncodeToString(key), nil
}

func validateHash(hash string) error {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" || parts[1] != "600000" || len(parts[2]) != 32 || len(parts[3]) != 64 {
		return errors.New("generate a password hash with `apaste hash-password`")
	}
	for _, part := range parts[2:] {
		if _, err := hex.DecodeString(part); err != nil {
			return errors.New("invalid password hash encoding")
		}
	}
	return nil
}

func checkPassword(hash, password string) bool {
	if len(password) > 1024 || validateHash(hash) != nil {
		return false
	}
	parts := strings.Split(hash, "$")
	key, err := pbkdf2.Key(sha256.New, password, []byte(parts[2]), 600000, 32)
	return err == nil && subtle.ConstantTimeCompare([]byte(hex.EncodeToString(key)), []byte(parts[3])) == 1
}
