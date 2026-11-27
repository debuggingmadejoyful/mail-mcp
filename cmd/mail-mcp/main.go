package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dovijoel/mail-mcp/internal/accounts"
	"github.com/dovijoel/mail-mcp/internal/auth"
	"github.com/dovijoel/mail-mcp/internal/files"
	"github.com/dovijoel/mail-mcp/internal/vault"
)

type config struct {
	storeDir           string
	httpAddr           string
	publicURL          string
	allowWrites        bool
	encryptionKey      string
	googleID           string
	googleSecret       string
	microsoftID        string
	microsoftSecret    string
	microsoftDirectory string
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "tenant":
			os.Exit(tenantCommand(os.Args[2:]))
		case "keygen":
			fmt.Println(vault.GenerateKey())
			return
		}
	}
	cfg := config{
		encryptionKey:      os.Getenv("TOKEN_ENCRYPTION_KEY"),
		googleID:           os.Getenv("GOOGLE_CLIENT_ID"),
		googleSecret:       os.Getenv("GOOGLE_CLIENT_SECRET"),
		microsoftID:        os.Getenv("MICROSOFT_CLIENT_ID"),
		microsoftSecret:    os.Getenv("MICROSOFT_CLIENT_SECRET"),
		microsoftDirectory: envOr("MICROSOFT_DIRECTORY", "consumers"),
	}
	flag.StringVar(&cfg.storeDir, "store-dir", envOr("STORE_DIR", "store"), "directory holding the database and downloaded attachments")
	flag.StringVar(&cfg.httpAddr, "http", envOr("MCP_HTTP_ADDR", "127.0.0.1:8766"), "address to listen on")
	flag.StringVar(&cfg.publicURL, "public-url", os.Getenv("PUBLIC_URL"), "public URL of the MCP endpoint, such as https://mcp.example.com/mail")
	flag.BoolVar(&cfg.allowWrites, "allow-writes", envBool("ALLOW_WRITES", false), "expose the tools that send mail and change mail and calendars (default: read-only)")
	flag.Parse()

	if err := run(cfg); err != nil {
		log.Fatal(err)
	}
}

func run(cfg config) error {
	if cfg.publicURL == "" {
		return fmt.Errorf("PUBLIC_URL is required, such as https://mcp.example.com/mail")
	}
	if cfg.encryptionKey == "" {
		return fmt.Errorf("TOKEN_ENCRYPTION_KEY is required; generate one with: mail-mcp keygen")
	}
	tokenVault, err := vault.New(cfg.encryptionKey)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.storeDir, 0o700); err != nil {
		return fmt.Errorf("create store directory: %w", err)
	}
	store, err := auth.OpenStore(cfg.storeDir)
	if err != nil {
		return err
	}
	defer store.Close()
	accountStore, err := accounts.OpenStore(store.DB(), tokenVault)
	if err != nil {
		return err
	}

	publicURL := strings.TrimRight(cfg.publicURL, "/")
	manager := accounts.NewManager(accounts.Options{
		Store:     accountStore,
		PublicURL: publicURL,
		Providers: []accounts.OAuthProvider{
			accounts.GoogleProvider(cfg.googleID, cfg.googleSecret),
			accounts.MicrosoftProvider(cfg.microsoftID, cfg.microsoftSecret, cfg.microsoftDirectory),
		},
		Logf: log.Printf,
	})
	configured := manager.Providers()
	if len(configured) == 0 {
		log.Printf("no provider is configured: set GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET, or MICROSOFT_CLIENT_ID and MICROSOFT_CLIENT_SECRET")
	}
	for _, p := range configured {
		log.Printf("%s enabled, redirect URI %s", p.Name, manager.RedirectURL(p.ID))
	}

	authServer, err := auth.NewServer(auth.Config{PublicURL: publicURL, Store: store, Connector: manager, Logf: log.Printf})
	if err != nil {
		return err
	}
	fileStore, err := files.NewStore(filepath.Join(cfg.storeDir, "files"), publicURL+"/files")
	if err != nil {
		return err
	}
	if cfg.allowWrites {
		log.Printf("writes are ENABLED for every tenant: the tools that send mail and change mail and calendars are exposed")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	perTenant := &servers{manager: manager, files: fileStore, allowWrites: cfg.allowWrites}
	prefix := authServer.Prefix()
	mux := http.NewServeMux()
	authServer.Register(mux)
	mux.Handle(prefix, authServer.RequireToken(mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return perTenant.forTenant(auth.TenantFromContext(r.Context()))
	}, nil)))
	mux.Handle("GET "+prefix+"/files/{id}/{name}", authServer.RequireToken(fileStore.Handler(func(r *http.Request) string {
		return auth.TenantFromContext(r.Context())
	})))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	go authServer.Sweep(ctx)
	go fileStore.Sweep(ctx)

	httpServer := &http.Server{Addr: cfg.httpAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("mail MCP server listening on %s, public URL %s", cfg.httpAddr, publicURL)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("HTTP server error: %v", err)
			stop()
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return httpServer.Shutdown(shutdownCtx)
}
