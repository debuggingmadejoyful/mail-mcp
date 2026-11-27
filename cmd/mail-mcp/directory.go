package main

import (
	"context"
	"fmt"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dovijoel/mail-mcp/internal/accounts"
	"github.com/dovijoel/mail-mcp/internal/files"
	"github.com/dovijoel/mail-mcp/internal/mcpserver"
	"github.com/dovijoel/mail-mcp/internal/provider"
	"github.com/dovijoel/mail-mcp/internal/provider/google"
	"github.com/dovijoel/mail-mcp/internal/provider/microsoft"
)

type directory struct {
	manager  *accounts.Manager
	tenantID string
}

func (d directory) Accounts(context.Context) ([]mcpserver.Account, error) {
	stored, err := d.manager.List(d.tenantID)
	if err != nil {
		return nil, err
	}
	out := make([]mcpserver.Account, 0, len(stored))
	for _, a := range stored {
		out = append(out, mcpserver.Account{
			Label:          a.Label,
			Provider:       a.Provider,
			Email:          a.Email,
			NeedsReconnect: a.Status == accounts.StatusNeedsReconnect,
		})
	}
	return out, nil
}

func (d directory) Provider(_ context.Context, label string) (provider.Provider, error) {
	stored, err := d.manager.List(d.tenantID)
	if err != nil {
		return nil, err
	}
	for _, a := range stored {
		if a.Label != label {
			continue
		}
		client := d.manager.HTTPClient(a)
		switch a.Provider {
		case "google":
			return google.New(client, a.Email), nil
		case "microsoft":
			return microsoft.New(client, a.Email), nil
		}
		return nil, fmt.Errorf("the account %q uses the provider %q, which this server does not support", label, a.Provider)
	}
	return nil, fmt.Errorf("there is no account %q", label)
}

type servers struct {
	manager     *accounts.Manager
	files       *files.Store
	allowWrites bool

	mu       sync.Mutex
	byTenant map[string]*mcp.Server
}

func (s *servers) forTenant(tenantID string) *mcp.Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byTenant == nil {
		s.byTenant = map[string]*mcp.Server{}
	}
	srv, ok := s.byTenant[tenantID]
	if !ok {
		srv = mcpserver.New(directory{manager: s.manager, tenantID: tenantID}, mcpserver.Options{
			AllowWrites: s.allowWrites,
			AccountsURL: s.manager.AccountsURL(),
			Files:       s.files.For(tenantID),
		})
		s.byTenant[tenantID] = srv
	}
	return srv
}
