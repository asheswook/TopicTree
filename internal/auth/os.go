package auth

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The OS backends keep one item per provider: service s.service, account
// the provider name, the credential's JSON as the secret. Neither can list
// its items cheaply, so the names are also kept, without secrets, in
// dir/accounts.json.

// keychainChunk is the most secret bytes one keychain item holds:
// "security -i" reads lines of at most 4 KiB and the secret is hex encoded
// (-X), which keeps it out of the process list. A longer credential, such as
// a ChatGPT sign-in with its three JWTs, is split: the provider's item holds
// "chunks:N" and items "<provider>#1" … "<provider>#N" hold the parts.
const keychainChunk = 1900

const chunksPrefix = "chunks:"

func (s *Store) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, s.tool, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("auth: %s %s: %w: %s", filepath.Base(s.tool), args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// keychainRead returns one item's secret; found is false when it does not exist.
func (s *Store) keychainRead(ctx context.Context, account string) (secret []byte, found bool, err error) {
	cmd := exec.CommandContext(ctx, s.tool, "find-generic-password", "-s", s.service, "-a", account, "-w")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 44 { // errSecItemNotFound
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("auth: keychain read %s: %w: %s", account, err, strings.TrimSpace(stderr.String()))
	}
	return bytes.TrimSuffix(out, []byte("\n")), true, nil
}

func (s *Store) keychainWrite(ctx context.Context, account string, secret []byte) error {
	line := fmt.Sprintf("add-generic-password -U -s %s -a %s -l %s -X %s\n", s.service, account, s.service, hex.EncodeToString(secret))
	_, err := s.run(ctx, []byte(line), "-i")
	return err
}

func (s *Store) keychainRemove(ctx context.Context, account string) error {
	cmd := exec.CommandContext(ctx, s.tool, "delete-generic-password", "-s", s.service, "-a", account)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 44 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("auth: keychain delete %s: %w: %s", account, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (s *Store) keychainGet(ctx context.Context, name string) (Credential, error) {
	head, found, err := s.keychainRead(ctx, name)
	if err != nil {
		return Credential{}, err
	}
	if !found {
		return Credential{}, ErrNotFound
	}
	data := head
	if n, ok := strings.CutPrefix(string(head), chunksPrefix); ok {
		count, err := strconv.Atoi(n)
		if err != nil || count < 1 || count > 64 {
			return Credential{}, fmt.Errorf("auth: keychain %s: bad chunk header", name)
		}
		data = nil
		for i := 1; i <= count; i++ {
			part, found, err := s.keychainRead(ctx, name+"#"+strconv.Itoa(i))
			if err != nil {
				return Credential{}, err
			}
			if !found {
				return Credential{}, fmt.Errorf("auth: keychain %s: chunk %d is missing", name, i)
			}
			data = append(data, part...)
		}
	}
	var c Credential
	if err := json.Unmarshal(data, &c); err != nil {
		return Credential{}, fmt.Errorf("auth: keychain %s: %w", name, err)
	}
	return c, nil
}

func (s *Store) keychainPut(ctx context.Context, name string, c Credential) error {
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	old, _, err := s.keychainRead(ctx, name)
	if err != nil {
		return err
	}
	if len(data) <= keychainChunk {
		if err := s.keychainWrite(ctx, name, data); err != nil {
			return err
		}
	} else {
		var parts [][]byte
		for len(data) > 0 {
			n := min(len(data), keychainChunk)
			parts = append(parts, data[:n])
			data = data[n:]
		}
		for i, p := range parts {
			if err := s.keychainWrite(ctx, name+"#"+strconv.Itoa(i+1), p); err != nil {
				return err
			}
		}
		if err := s.keychainWrite(ctx, name, []byte(chunksPrefix+strconv.Itoa(len(parts)))); err != nil {
			return err
		}
		// Chunks beyond the new count, from a longer earlier credential.
		s.removeChunks(ctx, name, old, len(parts)+1)
		return s.index(name, true)
	}
	s.removeChunks(ctx, name, old, 1)
	return s.index(name, true)
}

// removeChunks deletes the chunk items from index from on that the old
// header named. Left-over chunks are unreadable without a header, so a
// failure is only untidy.
func (s *Store) removeChunks(ctx context.Context, name string, oldHead []byte, from int) {
	n, ok := strings.CutPrefix(string(oldHead), chunksPrefix)
	if !ok {
		return
	}
	count, err := strconv.Atoi(n)
	if err != nil {
		return
	}
	for i := from; i <= min(count, 64); i++ {
		_ = s.keychainRemove(ctx, name+"#"+strconv.Itoa(i)) // see above
	}
}

func (s *Store) keychainDelete(ctx context.Context, name string) error {
	old, _, err := s.keychainRead(ctx, name)
	if err != nil {
		return err
	}
	if err := s.keychainRemove(ctx, name); err != nil {
		return err
	}
	s.removeChunks(ctx, name, old, 1)
	return s.index(name, false)
}

func (s *Store) secretToolGet(ctx context.Context, name string) (Credential, error) {
	cmd := exec.CommandContext(ctx, s.tool, "lookup", "service", s.service, "account", name)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		// secret-tool exits 1 with no output when nothing matches.
		if _, ok := errors.AsType[*exec.ExitError](err); ok && stderr.Len() == 0 || err == nil {
			return Credential{}, ErrNotFound
		}
		return Credential{}, fmt.Errorf("auth: secret-tool lookup %s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	var c Credential
	if err := json.Unmarshal(out, &c); err != nil {
		return Credential{}, fmt.Errorf("auth: secret-tool %s: %w", name, err)
	}
	return c, nil
}

func (s *Store) secretToolPut(ctx context.Context, name string, c Credential) error {
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if _, err := s.run(ctx, data, "store", "--label", s.service+" "+name, "service", s.service, "account", name); err != nil {
		return err
	}
	return s.index(name, true)
}

func (s *Store) secretToolDelete(ctx context.Context, name string) error {
	if _, err := s.run(ctx, nil, "clear", "service", s.service, "account", name); err != nil {
		return err
	}
	return s.index(name, false)
}

// index adds or removes name in dir/accounts.json. The caller holds the lock.
func (s *Store) index(name string, add bool) error {
	names, err := s.indexNames()
	if err != nil {
		return err
	}
	names = slices.DeleteFunc(names, func(n string) bool { return n == name })
	if add {
		names = append(names, name)
	}
	slices.Sort(names)
	data, err := json.Marshal(names)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	return writeAtomic(filepath.Join(s.dir, "accounts.json"), data)
}

func (s *Store) indexNames() ([]string, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, "accounts.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		return nil, fmt.Errorf("auth: accounts.json: %w", err)
	}
	return names, nil
}

// Names lists the names credentials are stored under, sorted.
func (s *Store) Names() ([]string, error) {
	if s.backend == fileBackend {
		return s.fileNames()
	}
	return s.indexNames()
}
