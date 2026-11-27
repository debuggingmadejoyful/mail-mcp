package files

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const Lifetime = time.Hour

type Store struct {
	dir     string
	baseURL string
}

func NewStore(dir, baseURL string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir, baseURL: strings.TrimRight(baseURL, "/")}, nil
}

func safeSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00")
}

func cleanName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, strings.TrimSpace(name))
	name = strings.TrimLeft(name, ".")
	if name == "" {
		return "attachment"
	}
	if len(name) > 180 {
		name = name[len(name)-180:]
	}
	return name
}

type Sink struct {
	store    *Store
	tenantID string
}

func (s *Store) For(tenantID string) Sink {
	return Sink{store: s, tenantID: tenantID}
}

func (k Sink) Save(name string, data []byte) (string, error) {
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return "", err
	}
	id := hex.EncodeToString(token)
	name = cleanName(name)
	dir := filepath.Join(k.store.dir, k.tenantID, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		return "", err
	}
	return k.store.baseURL + "/" + id + "/" + url.PathEscape(name), nil
}

func (s *Store) Handler(tenantOf func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID, id, name := tenantOf(r), r.PathValue("id"), r.PathValue("name")
		if !safeSegment(tenantID) || !safeSegment(id) || !safeSegment(name) {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(filepath.Join(s.dir, tenantID, id, name))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) > Lifetime {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, no-store")
		http.ServeContent(w, r, name, info.ModTime(), f)
	})
}

func (s *Store) Sweep(ctx context.Context) {
	s.removeExpired(0)
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.removeExpired(Lifetime)
		}
	}
}

func (s *Store) removeExpired(olderThan time.Duration) {
	tenants, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, tenant := range tenants {
		tenantDir := filepath.Join(s.dir, tenant.Name())
		entries, err := os.ReadDir(tenantDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil || time.Since(info.ModTime()) < olderThan {
				continue
			}
			os.RemoveAll(filepath.Join(tenantDir, entry.Name()))
		}
	}
}
