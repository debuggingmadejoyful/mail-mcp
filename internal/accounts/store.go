package accounts

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dovijoel/mail-mcp/internal/auth"
	"github.com/dovijoel/mail-mcp/internal/vault"
)

const (
	StatusActive         = "active"
	StatusNeedsReconnect = "needs_reconnect"
	MaxPerTenant         = 12
)

var (
	ErrNotFound = errors.New("no such account")

	labelPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

type Account struct {
	ID        string
	TenantID  string
	Provider  string
	Label     string
	Email     string
	Status    string
	CreatedAt time.Time
}

type Token struct {
	Access  string    `json:"access"`
	Refresh string    `json:"refresh"`
	Expiry  time.Time `json:"expiry"`
}

type Store struct {
	db    *sql.DB
	vault *vault.Vault
}

func OpenStore(db *sql.DB, v *vault.Vault) (*Store, error) {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS mail_accounts (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			provider TEXT NOT NULL,
			label TEXT NOT NULL,
			email TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			token BLOB NOT NULL,
			created_at INTEGER NOT NULL,
			UNIQUE (tenant_id, label),
			UNIQUE (tenant_id, provider, email)
		);
	`); err != nil {
		return nil, fmt.Errorf("create account table: %w", err)
	}
	return &Store{db: db, vault: v}, nil
}

func NormalizeLabel(label string) string {
	return strings.ToLower(strings.TrimSpace(label))
}

func ValidLabel(label string) bool {
	return labelPattern.MatchString(label)
}

func (s *Store) seal(accountID string, token Token) ([]byte, error) {
	plain, err := json.Marshal(token)
	if err != nil {
		return nil, err
	}
	return s.vault.Seal(plain, accountID)
}

func (s *Store) Add(a Account, token Token) (Account, error) {
	a.ID = auth.NewSecret("", 8)
	a.Status = StatusActive
	a.CreatedAt = time.Now()
	sealed, err := s.seal(a.ID, token)
	if err != nil {
		return Account{}, err
	}
	if _, err := s.db.Exec(`INSERT INTO mail_accounts (id, tenant_id, provider, label, email, status, token, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.TenantID, a.Provider, a.Label, a.Email, a.Status, sealed, a.CreatedAt.Unix()); err != nil {
		return Account{}, fmt.Errorf("add account: %w", err)
	}
	return a, nil
}

func (s *Store) List(tenantID string) ([]Account, error) {
	rows, err := s.db.Query(`SELECT id, tenant_id, provider, label, email, status, created_at FROM mail_accounts WHERE tenant_id = ? ORDER BY created_at, id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var created int64
		if err := rows.Scan(&a.ID, &a.TenantID, &a.Provider, &a.Label, &a.Email, &a.Status, &created); err != nil {
			return nil, err
		}
		a.CreatedAt = time.Unix(created, 0)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) Get(tenantID, accountID string) (Account, error) {
	accounts, err := s.List(tenantID)
	if err != nil {
		return Account{}, err
	}
	for _, a := range accounts {
		if a.ID == accountID {
			return a, nil
		}
	}
	return Account{}, ErrNotFound
}

func (s *Store) Token(accountID string) (Token, error) {
	var sealed []byte
	err := s.db.QueryRow(`SELECT token FROM mail_accounts WHERE id = ?`, accountID).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, ErrNotFound
	}
	if err != nil {
		return Token{}, err
	}
	plain, err := s.vault.Open(sealed, accountID)
	if err != nil {
		return Token{}, fmt.Errorf("decrypt stored token: %w", err)
	}
	var token Token
	if err := json.Unmarshal(plain, &token); err != nil {
		return Token{}, err
	}
	return token, nil
}

func (s *Store) SaveToken(accountID string, token Token) error {
	sealed, err := s.seal(accountID, token)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(`UPDATE mail_accounts SET token = ?, status = ? WHERE id = ?`, sealed, StatusActive, accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetStatus(accountID, status string) error {
	_, err := s.db.Exec(`UPDATE mail_accounts SET status = ? WHERE id = ?`, status, accountID)
	return err
}

func (s *Store) Remove(tenantID, accountID string) error {
	res, err := s.db.Exec(`DELETE FROM mail_accounts WHERE id = ? AND tenant_id = ?`, accountID, tenantID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
