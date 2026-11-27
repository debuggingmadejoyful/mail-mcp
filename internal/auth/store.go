package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
	StatusRemoved  = "removed"
)

var ErrNotFound = errors.New("not found")

type Tenant struct {
	ID        string
	Name      string
	Status    string
	CreatedAt time.Time
}

type Store struct {
	db *sql.DB
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create store directory: %w", err)
	}
	dsn := "file:" + filepath.Join(dir, "auth.db") +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open auth database: %w", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS tenants (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			key_hash TEXT NOT NULL UNIQUE,
			status TEXT NOT NULL DEFAULT 'active',
			created_at INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS clients (
			id TEXT PRIMARY KEY,
			secret_hash TEXT NOT NULL DEFAULT '',
			metadata TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS tokens (
			hash TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			client_id TEXT NOT NULL,
			expires_at INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS tokens_tenant ON tokens(tenant_id);
	`); err != nil {
		db.Close()
		return nil, fmt.Errorf("create auth tables: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) DB() *sql.DB { return s.db }

func NewSecret(prefix string, size int) string {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + hex.EncodeToString(b)
}

func Hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func (s *Store) AddTenant(name string) (Tenant, string, error) {
	t := Tenant{ID: NewSecret("", 8), Name: name, Status: StatusActive, CreatedAt: time.Now()}
	key := NewSecret("mak_", 24)
	_, err := s.db.Exec(`INSERT INTO tenants (id, name, key_hash, status, created_at) VALUES (?, ?, ?, ?, ?)`,
		t.ID, t.Name, Hash(key), t.Status, t.CreatedAt.Unix())
	if err != nil {
		return Tenant{}, "", fmt.Errorf("add tenant: %w", err)
	}
	return t, key, nil
}

func (s *Store) RotateKey(name string) (string, error) {
	key := NewSecret("mak_", 24)
	res, err := s.db.Exec(`UPDATE tenants SET key_hash = ? WHERE name = ? AND status != 'removed'`, Hash(key), name)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	if err := s.revokeByName(name); err != nil {
		return "", err
	}
	return key, nil
}

func (s *Store) SetStatus(name, status string) error {
	res, err := s.db.Exec(`UPDATE tenants SET status = ? WHERE name = ?`, status, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if status != StatusActive {
		return s.revokeByName(name)
	}
	return nil
}

func (s *Store) revokeByName(name string) error {
	_, err := s.db.Exec(`DELETE FROM tokens WHERE tenant_id = (SELECT id FROM tenants WHERE name = ?)`, name)
	return err
}

func (s *Store) DeleteTenant(id string) error {
	_, err := s.db.Exec(`DELETE FROM tenants WHERE id = ?`, id)
	return err
}

func (s *Store) Tenants() ([]Tenant, error) {
	rows, err := s.db.Query(`SELECT id, name, status, created_at FROM tenants ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tenant
	for rows.Next() {
		var t Tenant
		var created int64
		if err := rows.Scan(&t.ID, &t.Name, &t.Status, &created); err != nil {
			return nil, err
		}
		t.CreatedAt = time.Unix(created, 0)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) TenantByName(name string) (Tenant, error) {
	return s.tenantWhere(`name = ?`, name)
}

func (s *Store) TenantByKey(key string) (Tenant, error) {
	t, err := s.tenantWhere(`key_hash = ?`, Hash(key))
	if err != nil {
		return Tenant{}, err
	}
	if t.Status != StatusActive {
		return Tenant{}, ErrNotFound
	}
	return t, nil
}

func (s *Store) tenantWhere(where string, arg any) (Tenant, error) {
	var t Tenant
	var created int64
	err := s.db.QueryRow(`SELECT id, name, status, created_at FROM tenants WHERE `+where, arg).
		Scan(&t.ID, &t.Name, &t.Status, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	if err != nil {
		return Tenant{}, err
	}
	t.CreatedAt = time.Unix(created, 0)
	return t, nil
}

func (s *Store) SaveClient(id, secretHash, metadata string) error {
	_, err := s.db.Exec(`INSERT INTO clients (id, secret_hash, metadata, created_at) VALUES (?, ?, ?, ?)`,
		id, secretHash, metadata, time.Now().Unix())
	return err
}

func (s *Store) ClientMetadata(id string) (secretHash, metadata string, err error) {
	err = s.db.QueryRow(`SELECT secret_hash, metadata FROM clients WHERE id = ?`, id).Scan(&secretHash, &metadata)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return secretHash, metadata, err
}

func (s *Store) AddAPIToken(name, token string) (string, error) {
	t, err := s.TenantByName(name)
	if err != nil {
		return "", err
	}
	if t.Status == StatusRemoved {
		return "", ErrNotFound
	}
	if token == "" {
		token = NewSecret("map_", 32)
	}
	if len(token) < 32 {
		return "", errors.New("an API token must be at least 32 characters")
	}
	if err := s.SaveToken(token, "api", t.ID, "", time.Now().AddDate(100, 0, 0)); err != nil {
		return "", err
	}
	return token, nil
}

func (s *Store) SaveToken(token, kind, tenantID, clientID string, expires time.Time) error {
	_, err := s.db.Exec(`INSERT INTO tokens (hash, kind, tenant_id, client_id, expires_at) VALUES (?, ?, ?, ?, ?)`,
		Hash(token), kind, tenantID, clientID, expires.Unix())
	return err
}

type TokenRecord struct {
	TenantID string
	ClientID string
	Expires  time.Time
}

func (s *Store) LookupToken(token, kind string) (TokenRecord, error) {
	var r TokenRecord
	var expires int64
	err := s.db.QueryRow(`
		SELECT t.tenant_id, t.client_id, t.expires_at FROM tokens t
		JOIN tenants n ON n.id = t.tenant_id
		WHERE t.hash = ? AND t.kind IN (?, ?) AND n.status = 'active'`, Hash(token), kind, kindAlias(kind)).
		Scan(&r.TenantID, &r.ClientID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return TokenRecord{}, ErrNotFound
	}
	if err != nil {
		return TokenRecord{}, err
	}
	r.Expires = time.Unix(expires, 0)
	if time.Now().After(r.Expires) {
		return TokenRecord{}, ErrNotFound
	}
	return r, nil
}

func kindAlias(kind string) string {
	if kind == "access" {
		return "api"
	}
	return kind
}

func (s *Store) ConsumeToken(token, kind string) (TokenRecord, error) {
	var r TokenRecord
	var expires int64
	err := s.db.QueryRow(`DELETE FROM tokens WHERE hash = ? AND kind = ? RETURNING tenant_id, client_id, expires_at`,
		Hash(token), kind).Scan(&r.TenantID, &r.ClientID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return TokenRecord{}, ErrNotFound
	}
	if err != nil {
		return TokenRecord{}, err
	}
	r.Expires = time.Unix(expires, 0)
	if time.Now().After(r.Expires) {
		return TokenRecord{}, ErrNotFound
	}
	var status string
	if err := s.db.QueryRow(`SELECT status FROM tenants WHERE id = ?`, r.TenantID).Scan(&status); err != nil || status != StatusActive {
		return TokenRecord{}, ErrNotFound
	}
	return r, nil
}

func (s *Store) DeleteToken(token string) error {
	_, err := s.db.Exec(`DELETE FROM tokens WHERE hash = ?`, Hash(token))
	return err
}

func (s *Store) PurgeExpired() error {
	_, err := s.db.Exec(`DELETE FROM tokens WHERE expires_at < ? AND kind != 'api'`, time.Now().Unix())
	return err
}
