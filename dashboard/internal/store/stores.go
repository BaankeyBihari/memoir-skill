package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

const (
	storeMarker = "store.json"
	storeSchema = 2
)

// ValidStore reports whether dir holds a store.json marker with the supported schema (FR-1.10, FR-5.7).
func ValidStore(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, storeMarker))
	if err != nil {
		return false
	}
	var marker struct {
		Schema int `json:"schema"`
	}
	return json.Unmarshal(data, &marker) == nil && marker.Schema == storeSchema
}

// StoreCache is memoir-ui's most-recently-used list of valid store roots, kept outside any store (FR-5.7).
type StoreCache struct {
	Path string
	mu   sync.Mutex
}

// List returns the cached stores, pruning entries that are gone or no longer valid.
func (c *StoreCache) List() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	stores := c.read()
	kept := slices.DeleteFunc(slices.Clone(stores), func(dir string) bool { return !ValidStore(dir) })
	if len(kept) != len(stores) {
		_ = c.write(kept)
	}
	return kept
}

// Touch moves dir to the front of the cache, adding it when new.
func (c *StoreCache) Touch(dir string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	stores := slices.DeleteFunc(c.read(), func(s string) bool { return s == dir })
	return c.write(append([]string{dir}, stores...))
}

func (c *StoreCache) read() []string {
	stores := make([]string, 0)
	data, err := os.ReadFile(c.Path)
	if err != nil || json.Unmarshal(data, &stores) != nil {
		return make([]string, 0)
	}
	return stores
}

func (c *StoreCache) write(stores []string) error {
	if c.Path == "" {
		return errors.New("store cache path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(c.Path), 0o750); err != nil {
		return err
	}
	data, err := json.Marshal(stores)
	if err != nil {
		return err
	}
	tmp := c.Path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.Path)
}
