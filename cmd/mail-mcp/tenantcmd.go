package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/dovijoel/mail-mcp/internal/accounts"
	"github.com/dovijoel/mail-mcp/internal/auth"
)

const tenantUsage = `usage: mail-mcp tenant <command> [flags]

  add <name>            create a tenant and print its access key
  list                  list tenants
  accounts <name>       list the mail accounts a tenant has connected
  add-token <name> [-value <token>]
                        issue a long-lived API bearer token for clients that cannot
                        do OAuth, or import an existing one with -value
  rotate-key <name>     issue a new access key and revoke every token, API tokens included
  disable <name>        refuse sign-in, keeping the connected accounts
  enable <name>         allow sign-in again
  remove <name>         delete the tenant and the stored access to its accounts

The store directory comes from -store-dir or STORE_DIR.
`

func tenantCommand(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, tenantUsage)
		return 2
	}
	fs := flag.NewFlagSet("tenant "+args[0], flag.ContinueOnError)
	storeDir := fs.String("store-dir", envOr("STORE_DIR", "store"), "store directory")
	value := fs.String("value", "", "existing token to import with add-token")
	if err := fs.Parse(reorderFlags(args[1:])); err != nil {
		return 2
	}

	store, err := auth.OpenStore(*storeDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()
	accountStore, err := accounts.OpenStore(store.DB(), nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	name := strings.TrimSpace(fs.Arg(0))
	if args[0] != "list" && name == "" {
		fmt.Fprint(os.Stderr, tenantUsage)
		return 2
	}

	switch args[0] {
	case "add":
		t, key, err := store.AddTenant(name)
		if err != nil {
			return fail(err)
		}
		fmt.Printf("Tenant:     %s (%s)\nAccess key: %s\n", t.Name, t.ID, key)
		fmt.Println("The key is shown once. Give it to the user over a private channel.")
	case "list":
		tenants, err := store.Tenants()
		if err != nil {
			return fail(err)
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tID\tSTATUS\tACCOUNTS\tCREATED")
		for _, t := range tenants {
			connected, err := accountStore.List(t.ID)
			if err != nil {
				return fail(err)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", t.Name, t.ID, t.Status, len(connected), t.CreatedAt.Format("2006-01-02"))
		}
		tw.Flush()
	case "accounts":
		t, err := store.TenantByName(name)
		if err != nil {
			return fail(err)
		}
		connected, err := accountStore.List(t.ID)
		if err != nil {
			return fail(err)
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "LABEL\tPROVIDER\tEMAIL\tSTATUS\tCONNECTED")
		for _, a := range connected {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", a.Label, a.Provider, a.Email, a.Status, a.CreatedAt.Format("2006-01-02"))
		}
		tw.Flush()
	case "add-token":
		token, err := store.AddAPIToken(name, strings.TrimSpace(*value))
		if err != nil {
			return fail(err)
		}
		if *value != "" {
			fmt.Printf("Imported the token for %s.\n", name)
		} else {
			fmt.Printf("API token: %s\nSend it as Authorization: Bearer <token>. It is shown once.\n", token)
		}
	case "rotate-key":
		key, err := store.RotateKey(name)
		if err != nil {
			return fail(err)
		}
		fmt.Printf("Access key: %s\nEvery client signed in as %s has been signed out.\n", key, name)
	case "disable":
		if err := store.SetStatus(name, auth.StatusDisabled); err != nil {
			return fail(err)
		}
		fmt.Printf("%s disabled.\n", name)
	case "enable":
		if err := store.SetStatus(name, auth.StatusActive); err != nil {
			return fail(err)
		}
		fmt.Printf("%s enabled.\n", name)
	case "remove":
		t, err := store.TenantByName(name)
		if err != nil {
			return fail(err)
		}
		if err := store.DeleteTenant(t.ID); err != nil {
			return fail(err)
		}
		fmt.Printf("%s removed, with the stored access to its accounts. Revoke the app in each Google and Microsoft account to end the grant there too.\n", name)
	default:
		fmt.Fprint(os.Stderr, tenantUsage)
		return 2
	}
	return 0
}

func reorderFlags(args []string) []string {
	var flags, rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			if flagName := strings.TrimLeft(a, "-"); (flagName == "store-dir" || flagName == "value") && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			rest = append(rest, a)
		}
	}
	return append(flags, rest...)
}

func fail(err error) int {
	if errors.Is(err, auth.ErrNotFound) {
		fmt.Fprintln(os.Stderr, "no such tenant")
	} else {
		fmt.Fprintln(os.Stderr, err)
	}
	return 1
}
