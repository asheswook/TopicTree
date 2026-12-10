package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// readFile reads dir/credentials.json; a missing file is an empty map. A
// file other users can read is refused rather than trusted.
func (s *Store) readFile() (map[string]Credential, error) {
	path := filepath.Join(s.dir, "credentials.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Credential{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("auth: %s is readable by other users (mode %v); chmod 600 it", path, st.Mode().Perm())
	}
	all := map[string]Credential{}
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("auth: %s: %w", path, err)
	}
	return all, nil
}

func (s *Store) fileGet(name string) (Credential, error) {
	all, err := s.readFile()
	if err != nil {
		return Credential{}, err
	}
	c, ok := all[name]
	if !ok {
		return Credential{}, ErrNotFound
	}
	return c, nil
}

// filePut sets (c != nil) or removes (c == nil) one entry. The caller holds
// the lock.
func (s *Store) filePut(name string, c *Credential) error {
	all, err := s.readFile()
	if err != nil {
		return err
	}
	if c == nil {
		delete(all, name)
	} else {
		all[name] = *c
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	return writeAtomic(filepath.Join(s.dir, "credentials.json"), data)
}

func (s *Store) fileNames() ([]string, error) {
	all, err := s.readFile()
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(all)), nil
}

// writeAtomic writes data to a 0600 temporary file next to path, syncs it
// and renames it over path.
func writeAtomic(path string, data []byte) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name()) // the write already failed
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("auth: %w", err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err1 := f.Close(); err1 != nil && err == nil {
		err = err1
	}
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	return nil
}
