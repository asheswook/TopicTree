// Command topictree is a topic-tree memory for coding agents (a Go port of
// Cracker's knowledge tree).
//
//	topictree login <provider> [flags]   connect a model (docs/LOGIN.md)
//	topictree accounts                   list what is connected
//	topictree logout <provider>          disconnect one
//	topictree serve [flags]              the HTTP API plus the growth loop
//	topictree hook <agent> <event>       an agent hook (Claude Code, Codex)
//	topictree mcp [flags]                the MCP server (stdio), a proxy to topictree serve
//	topictree install <agent> [--write]  print or write an agent's configuration
//	topictree version                    print the build version
//
// See docs/SERVICE.md and docs/ADAPTERS.md.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "topictree:", err)
		os.Exit(1)
	}
}

const usage = `usage: topictree <command> [flags]

commands:
  login     connect a model: chatgpt, claude, cliproxy, anthropic, openai, cloudflare
  accounts  list what is connected
  logout    disconnect a provider
  serve     run the HTTP API and the growth loop
  hook      run an agent hook: topictree hook <claude|codex> <user-prompt-submit|stop>
  mcp       run the MCP server on stdin/stdout
  install   print (or --write) the config for claude, codex or opencode
  version   print the build version

Run "topictree <command> -h" for a command's flags.
`

// run is the whole program. ctx ends on SIGINT or SIGTERM.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return runWith(ctx, args, stdin, stdout, stderr, newModels)
}

// runWith is run with the function that builds the models from the
// configuration, so tests can serve with scripted models.
func runWith(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, build func(context.Context, config) (models, error)) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errors.New("no command")
	}
	switch args[0] {
	case "serve":
		cfg, err := parseServe(args[1:], stderr, os.Getenv)
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		if err != nil {
			return err
		}
		m, err := build(ctx, cfg)
		if err != nil {
			return err
		}
		return serve(ctx, cfg, m, stdout, stderr)
	case "login":
		return runLogin(ctx, args[1:], cmdEnv{stdin: bufio.NewReader(stdin), stdout: stdout, stderr: stderr, getenv: os.Getenv})
	case "accounts":
		return runAccounts(ctx, args[1:], cmdEnv{stdin: bufio.NewReader(stdin), stdout: stdout, stderr: stderr, getenv: os.Getenv})
	case "logout":
		return runLogout(ctx, args[1:], cmdEnv{stdin: bufio.NewReader(stdin), stdout: stdout, stderr: stderr, getenv: os.Getenv})
	case "hook":
		return runHook(ctx, args[1:], stdin, stdout, stderr, os.Getenv)
	case "mcp":
		return runMCP(ctx, args[1:], stdin, stdout, stderr, os.Getenv)
	case "install":
		return runInstall(args[1:], stdout, stderr, os.Getenv, time.Now())
	case "version", "-version", "--version":
		fmt.Fprintln(stdout, "topictree", version())
		return nil
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	}
	fmt.Fprint(stderr, usage)
	return fmt.Errorf("unknown command %q", args[0])
}

// version is the module version the binary was built from. A build from a
// checkout (go build) has a pseudo-version naming the commit, with +dirty
// for uncommitted changes.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "(unknown)"
	}
	return info.Main.Version
}
