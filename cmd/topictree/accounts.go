package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"time"

	"github.com/asheswook/topictree/internal/auth"
	"github.com/asheswook/topictree/internal/chatgpt"
)

// knownProviders are the names topictree accounts lists, in order.
var knownProviders = append(slices.Clone(growthProviders), provCloudflare)

// runAccounts is topictree accounts: what is connected, never a secret.
func runAccounts(ctx context.Context, args []string, e cmdEnv) error {
	fs := flag.NewFlagSet("topictree accounts", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	creds := fs.String("credentials", "", "credential store: keychain, secret-tool or file (default: the OS keychain if there is one)")
	if err := parseLogin(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	st, err := storeOrErr(*creds, e)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "credentials: %s\n", st.Backend())
	n := 0
	for _, p := range knownProviders {
		c, err := st.Get(ctx, p)
		if errors.Is(err, auth.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		n++
		fmt.Fprintf(e.stdout, "  %-11s %s\n", p, describe(p, c))
	}
	if n == 0 {
		fmt.Fprintln(e.stdout, "  nothing connected: run topictree login <provider> (topictree login -h)")
	}
	return nil
}

// describe is one provider's line in topictree accounts.
func describe(provider string, c auth.Credential) string {
	connected := ""
	if !c.Connected.IsZero() {
		connected = ", connected " + c.Connected.Local().Format(time.DateOnly)
	}
	p := presetFor(provider, c)
	model := p.Growth
	if c.Model != "" {
		model = c.Model
	}
	switch provider {
	case provChatGPT:
		if c.OAuth == nil {
			return "no sign-in" + connected
		}
		mode := "forced tool calls (not probed)"
		if c.TextJSON {
			mode = "JSON-text answers (probe: no forced calls)"
		}
		return fmt.Sprintf("signed in as %s, growth %s, %s, token expires %s%s",
			orUnknown(chatgpt.Email(*c.OAuth)), model, mode, c.OAuth.ExpiresAt.Local().Format(time.DateTime), connected)
	case provClaudeCLI:
		return fmt.Sprintf("%s, growth %s%s", c.Binary, model, connected)
	case provCLIProxy:
		return fmt.Sprintf("%s, key %s, growth %s via /v1/%s%s", c.URL, mask(c.Key), model, c.API, connected)
	case provCloudflare:
		token := "API token " + mask(c.Key)
		if c.Binary != "" {
			token = "wrangler login (" + c.Binary + ")"
		}
		return fmt.Sprintf("account %s, %s%s", c.Account, token, connected)
	}
	return fmt.Sprintf("key %s, growth %s%s", mask(c.Key), model, connected)
}

// runLogout is topictree logout <provider>.
func runLogout(ctx context.Context, args []string, e cmdEnv) error {
	if len(args) == 0 {
		return errors.New("topictree logout: want a provider (topictree accounts lists them)")
	}
	provider := args[0]
	if provider == "claude" {
		provider = provClaudeCLI
	}
	fs := flag.NewFlagSet("topictree logout "+provider, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	creds := fs.String("credentials", "", "credential store: keychain, secret-tool or file (default: the OS keychain if there is one)")
	if err := parseLogin(fs, args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if !slices.Contains(knownProviders, provider) {
		return fmt.Errorf("topictree logout: unknown provider %q", provider)
	}
	st, err := storeOrErr(*creds, e)
	if err != nil {
		return err
	}
	if provider == provChatGPT {
		revoked, err := chatgpt.Logout(ctx, &chatgpt.Client{}, st)
		if errors.Is(err, auth.ErrNotFound) {
			return fmt.Errorf("topictree logout: %s is not connected", provider)
		}
		if err != nil {
			return err
		}
		if revoked {
			fmt.Fprintln(e.stdout, "chatgpt: signed out; the refresh token was revoked")
		} else {
			fmt.Fprintln(e.stdout, "chatgpt: signed out locally; the issuer did not confirm revocation")
		}
		return nil
	}
	if err := st.Delete(ctx, provider); errors.Is(err, auth.ErrNotFound) {
		return fmt.Errorf("topictree logout: %s is not connected", provider)
	} else if err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "%s: removed\n", provider)
	return nil
}
