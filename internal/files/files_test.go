package files

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, store *Store, tenantID, path string) (int, string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /mail/files/{id}/{name}", store.Handler(func(*http.Request) string { return tenantID }))
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	body, _ := io.ReadAll(recorder.Body)
	return recorder.Code, string(body)
}

func TestSavedFileIsServedOnlyToItsTenant(t *testing.T) {
	store, err := NewStore(t.TempDir(), "https://mcp.example.com/mail/files/")
	if err != nil {
		t.Fatal(err)
	}
	link, err := store.For("tenant-a").Save("Q3 report.pdf", []byte("pdf-bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, "https://mcp.example.com/mail/files/") || !strings.HasSuffix(link, "/Q3%20report.pdf") {
		t.Fatalf("link: %s", link)
	}
	path := strings.TrimPrefix(link, "https://mcp.example.com")
	if code, body := serve(t, store, "tenant-a", path); code != http.StatusOK || body != "pdf-bytes" {
		t.Fatalf("owner: %d %q", code, body)
	}
	if code, _ := serve(t, store, "tenant-b", path); code != http.StatusNotFound {
		t.Fatalf("another tenant fetched the file: %d", code)
	}
	if code, _ := serve(t, store, "", path); code != http.StatusNotFound {
		t.Fatalf("a request with no tenant fetched the file: %d", code)
	}
}

func TestHostileNamesStayInsideTheStore(t *testing.T) {
	dir := t.TempDir()
	store, _ := NewStore(dir, "https://mcp.example.com/mail/files")
	for _, name := range []string{"../../etc/passwd", `..\..\boot.ini`, "/abs/path.txt", "...hidden", "", "a\x00b"} {
		link, err := store.For("tenant-a").Save(name, []byte("x"))
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if strings.Contains(link, "..%2F") || strings.Contains(link, "../") {
			t.Errorf("%q produced the link %s", name, link)
		}
	}
	filepath.WalkDir(filepath.Dir(dir), func(path string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() && !strings.HasPrefix(path, filepath.Join(dir, "tenant-a")+string(filepath.Separator)) {
			t.Errorf("a file was written outside the tenant directory: %s", path)
		}
		return nil
	})
	if code, _ := serve(t, store, "..", "/mail/files/x/y"); code != http.StatusNotFound {
		t.Fatalf("a dot-dot tenant was served: %d", code)
	}
}

func TestFilesExpireAfterAnHour(t *testing.T) {
	dir := t.TempDir()
	store, _ := NewStore(dir, "https://mcp.example.com/mail/files")
	link, _ := store.For("tenant-a").Save("old.txt", []byte("x"))
	path := strings.TrimPrefix(link, "https://mcp.example.com")
	id := strings.Split(path, "/")[3]
	stale := time.Now().Add(-Lifetime - time.Minute)
	os.Chtimes(filepath.Join(dir, "tenant-a", id, "old.txt"), stale, stale)
	os.Chtimes(filepath.Join(dir, "tenant-a", id), stale, stale)
	fresh, _ := store.For("tenant-a").Save("new.txt", []byte("y"))

	if code, _ := serve(t, store, "tenant-a", path); code != http.StatusNotFound {
		t.Fatalf("an expired file was served: %d", code)
	}
	store.removeExpired(Lifetime)
	if _, err := os.Stat(filepath.Join(dir, "tenant-a", id)); !os.IsNotExist(err) {
		t.Fatal("the expired file was not swept")
	}
	if code, _ := serve(t, store, "tenant-a", strings.TrimPrefix(fresh, "https://mcp.example.com")); code != http.StatusOK {
		t.Fatalf("the sweep removed a fresh file: %d", code)
	}
}
