package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dovijoel/mail-mcp/internal/provider"
)

const perAccountTimeout = 45 * time.Second

type Account struct {
	Label          string `json:"account"`
	Provider       string `json:"provider"`
	Email          string `json:"email"`
	NeedsReconnect bool   `json:"needs_reconnect,omitempty"`
}

type Directory interface {
	Accounts(ctx context.Context) ([]Account, error)
	Provider(ctx context.Context, label string) (provider.Provider, error)
}

type AccountError struct {
	Account string `json:"account"`
	Error   string `json:"error"`
}

func normalize(label string) string {
	return strings.ToLower(strings.TrimSpace(label))
}

func labels(accounts []Account) string {
	names := make([]string, 0, len(accounts))
	for _, a := range accounts {
		names = append(names, a.Label)
	}
	return strings.Join(names, ", ")
}

func (s *Server) connectHint() string {
	if s.accountsURL == "" {
		return ""
	}
	return "; the user connects accounts at " + s.accountsURL
}

func (s *Server) find(accounts []Account, label string) (Account, error) {
	for _, a := range accounts {
		if a.Label == label {
			return a, nil
		}
	}
	if len(accounts) == 0 {
		return Account{}, fmt.Errorf("there is no account %q and none is connected%s", label, s.connectHint())
	}
	return Account{}, fmt.Errorf("there is no account %q; connected accounts: %s", label, labels(accounts))
}

func (s *Server) one(ctx context.Context, label string, mustBeNamed bool) (Account, provider.Provider, error) {
	accounts, err := s.directory.Accounts(ctx)
	if err != nil {
		return Account{}, nil, fmt.Errorf("listing accounts: %w", err)
	}
	label = normalize(label)
	var chosen Account
	switch {
	case label != "":
		if chosen, err = s.find(accounts, label); err != nil {
			return Account{}, nil, err
		}
	case len(accounts) == 0:
		return Account{}, nil, fmt.Errorf("no mail account is connected%s", s.connectHint())
	case mustBeNamed:
		return Account{}, nil, fmt.Errorf("pass account to choose which account this acts on; connected accounts: %s", labels(accounts))
	case len(accounts) > 1:
		return Account{}, nil, fmt.Errorf("several accounts are connected, so pass account; connected accounts: %s", labels(accounts))
	default:
		chosen = accounts[0]
	}
	client, err := s.directory.Provider(ctx, chosen.Label)
	if err != nil {
		return Account{}, nil, err
	}
	return chosen, client, nil
}

func (s *Server) several(ctx context.Context, requested []string) ([]Account, error) {
	accounts, err := s.directory.Accounts(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing accounts: %w", err)
	}
	if len(accounts) == 0 {
		return nil, fmt.Errorf("no mail account is connected%s", s.connectHint())
	}
	if len(requested) == 0 {
		return accounts, nil
	}
	var chosen []Account
	seen := map[string]bool{}
	for _, label := range requested {
		label = normalize(label)
		if label == "" || seen[label] {
			continue
		}
		seen[label] = true
		account, err := s.find(accounts, label)
		if err != nil {
			return nil, err
		}
		chosen = append(chosen, account)
	}
	if len(chosen) == 0 {
		return accounts, nil
	}
	return chosen, nil
}

type outcome[T any] struct {
	account Account
	value   T
	err     error
}

func fanOut[T any](ctx context.Context, s *Server, accounts []Account, work func(context.Context, Account, provider.Provider) (T, error)) []outcome[T] {
	results := make([]outcome[T], len(accounts))
	var wg sync.WaitGroup
	for i, account := range accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scoped, cancel := context.WithTimeout(ctx, perAccountTimeout)
			defer cancel()
			results[i].account = account
			client, err := s.directory.Provider(scoped, account.Label)
			if err != nil {
				results[i].err = err
				return
			}
			results[i].value, results[i].err = work(scoped, account, client)
		}()
	}
	wg.Wait()
	return results
}

func failures[T any](results []outcome[T]) []AccountError {
	var out []AccountError
	for _, r := range results {
		if r.err != nil {
			out = append(out, AccountError{Account: r.account.Label, Error: r.err.Error()})
		}
	}
	return out
}

func allFailed[T any](results []outcome[T]) error {
	if len(results) == 0 {
		return nil
	}
	var parts []string
	for _, r := range results {
		if r.err == nil {
			return nil
		}
		parts = append(parts, r.account.Label+": "+r.err.Error())
	}
	return fmt.Errorf("every account failed: %s", strings.Join(parts, "; "))
}
