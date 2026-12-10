package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/asheswook/topictree/internal/auth"
)

// config is topictree serve's configuration. Every field is a flag; a flag that is
// not given is taken from the environment (TOPICTREE_ plus the flag name in upper
// case with - as _), then from the config file (a JSON object keyed by flag
// name), then from the default.
type config struct {
	Addr            string
	DB              string
	Token           string
	ShutdownTimeout time.Duration
	MaxBody         int64
	LogLevel        slog.Level

	// Workers AI (Clef and bge-m3).
	CFAccount, CFToken string
	// Judge is the recall judge; only "clef" exists (docs/JUDGES.md).
	// JudgeConfidence is its confidence gate; 0 means the judge's default
	// (clef: 0.35).
	Judge           string
	JudgeConfidence float64

	// Growth is the growth provider (providers.go); "" means the only one
	// connected. GrowthModel, AuxModel and Effort override its preset.
	Growth, GrowthModel, AuxModel, Effort string

	// Credentials is where logins are stored: "" picks the OS keychain
	// where there is one, else "file" (credentialStore).
	Credentials string
	getenv      func(string) string
}

// fallbacks are other environment variables read when TOPICTREE_<flag> is unset.
var fallbacks = map[string][]string{
	"cf-account": {"CLOUDFLARE_ACCOUNT_ID"},
	"cf-token":   {"CLOUDFLARE_API_TOKEN"},
}

// parseServe parses topictree serve's flags, then overlays the environment and the
// config file on the flags that were not given. A missing config file is not
// an error unless --config named it.
func parseServe(args []string, stderr io.Writer, getenv func(string) string) (config, error) {
	var c config
	fs := flag.NewFlagSet("topictree serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "config file (JSON object keyed by flag name; default $XDG_CONFIG_HOME/topictree/config.json)")
	fs.StringVar(&c.Addr, "addr", "127.0.0.1:7477", "listen address")
	fs.StringVar(&c.DB, "db", "", "database: sqlite:///path/topictree.db or postgres://... (default sqlite://$XDG_DATA_HOME/topictree/topictree.db)")
	fs.StringVar(&c.Token, "token", "", "bearer token required on every /v1 request (required)")
	fs.DurationVar(&c.ShutdownTimeout, "shutdown-timeout", 10*time.Second, "how long shutdown may take after SIGINT or SIGTERM")
	fs.Int64Var(&c.MaxBody, "max-body", 1<<20, "request body limit in bytes")
	fs.TextVar(&c.LogLevel, "log-level", slog.LevelInfo, "log level: debug, info, warn, error")
	fs.StringVar(&c.CFAccount, "cf-account", "", "Cloudflare account id for Workers AI (Clef, bge-m3)")
	fs.StringVar(&c.CFToken, "cf-token", "", "Cloudflare API token for Workers AI")
	fs.StringVar(&c.Judge, "judge", "clef", "recall judge: clef (docs/JUDGES.md)")
	fs.Float64Var(&c.JudgeConfidence, "judge-confidence", 0, "confidence at or above which the judge decides alone (0: the judge's default, clef 0.35)")
	fs.StringVar(&c.Growth, "growth", "", "growth provider: chatgpt, claude-cli, cliproxy, anthropic or openai (default: the only one connected)")
	fs.StringVar(&c.GrowthModel, "growth-model", "", "growth model id (default: the provider's preset)")
	fs.StringVar(&c.AuxModel, "aux-model", "", "recall auxiliary model id (default: the provider's preset)")
	fs.StringVar(&c.Effort, "effort", "", "reasoning effort of the growth model (default: the provider's preset)")
	fs.StringVar(&c.Credentials, "credentials", "", "credential store: keychain, secret-tool or file (default: the OS keychain if there is one)")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() > 0 {
		return c, fmt.Errorf("topictree serve: unexpected argument %q", fs.Arg(0))
	}
	if err := overlay(fs, *configPath, getenv); err != nil {
		return c, err
	}
	c.getenv = getenv
	if c.DB == "" {
		c.DB = "sqlite://" + filepath.Join(xdg(getenv, "XDG_DATA_HOME", ".local/share"), "topictree", "topictree.db")
	}
	return c, c.check()
}

// overlay sets every flag of fs that was not given on the command line from
// the environment (TOPICTREE_<FLAG>), then from the config file (configPath, else
// $TOPICTREE_CONFIG, else $XDG_CONFIG_HOME/topictree/config.json), leaving the default
// otherwise. The flag set must have a "config" flag.
func overlay(fs *flag.FlagSet, configPath string, getenv func(string) string) error {
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	file, err := readConfig(configPath, given["config"], getenv)
	if err != nil {
		return err
	}
	var overlayErr error
	fs.VisitAll(func(f *flag.Flag) {
		if given[f.Name] || f.Name == "config" || overlayErr != nil {
			return
		}
		value, from, ok := lookup(f.Name, getenv, file)
		if !ok {
			return
		}
		if err := fs.Set(f.Name, value); err != nil {
			overlayErr = fmt.Errorf("%s: %s: %v", from, f.Name, err)
		}
	})
	return overlayErr
}

// lookup finds a value for flag name outside the command line.
func lookup(name string, getenv func(string) string, file map[string]string) (value, from string, ok bool) {
	env := "TOPICTREE_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	for _, k := range append([]string{env}, fallbacks[name]...) {
		if v := getenv(k); v != "" {
			return v, "$" + k, true
		}
	}
	if v, ok := file[name]; ok {
		return v, "config file", true
	}
	return "", "", false
}

// readConfig reads the config file as flag values. JSON strings, numbers
// and booleans are accepted.
func readConfig(path string, explicit bool, getenv func(string) string) (map[string]string, error) {
	if path == "" {
		path = getenv("TOPICTREE_CONFIG")
		explicit = path != ""
	}
	if path == "" {
		path = filepath.Join(xdg(getenv, "XDG_CONFIG_HOME", ".config"), "topictree", "config.json")
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && !explicit {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		switch v := v.(type) {
		case string:
			out[k] = v
		case float64:
			out[k] = strconv.FormatFloat(v, 'f', -1, 64)
		case bool:
			out[k] = strconv.FormatBool(v)
		default:
			return nil, fmt.Errorf("config %s: %s: want a string, number or boolean", path, k)
		}
	}
	return out, nil
}

// store opens the credential store of c.
func (c config) store() (*auth.Store, error) {
	return credentialStore(c.Credentials, c.getenv)
}

// credentialStore opens the credential store: kind as --credentials, with
// the lock (and the file backend's file) under $XDG_CONFIG_HOME/topictree.
func credentialStore(kind string, getenv func(string) string) (*auth.Store, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	return auth.Open(filepath.Join(xdg(getenv, "XDG_CONFIG_HOME", ".config"), "topictree"), kind, getenv("TOPICTREE_KEYCHAIN_SERVICE"))
}

func xdg(getenv func(string) string, name, fallback string) string {
	if v := getenv(name); v != "" {
		return v
	}
	return filepath.Join(getenv("HOME"), fallback)
}

func (c config) check() error {
	switch {
	case c.Token == "":
		return errors.New("topictree serve: no bearer token: set --token, $TOPICTREE_TOKEN or \"token\" in the config file")
	case c.Judge != "clef":
		return fmt.Errorf("topictree serve: --judge %q: want clef", c.Judge)
	case c.JudgeConfidence < 0 || c.JudgeConfidence > 1:
		return fmt.Errorf("topictree serve: --judge-confidence %v: want 0 to 1", c.JudgeConfidence)
	case c.ShutdownTimeout <= 0:
		return errors.New("topictree serve: --shutdown-timeout must be positive")
	case c.MaxBody <= 0:
		return errors.New("topictree serve: --max-body must be positive")
	}
	return nil
}
