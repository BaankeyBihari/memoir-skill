package store

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func makeStore(t *testing.T, marker string) string {
	t.Helper()
	dir := t.TempDir()
	if marker != "" {
		mustWriteFile(t, filepath.Join(dir, storeMarker), marker)
	}
	return dir
}

func TestValidStore(t *testing.T) {
	for _, tc := range []struct {
		marker string
		want   bool
	}{
		{`{"schema": 2, "created_by": "dev"}`, true},
		{`{"schema": 3}`, false},
		{`{"schema": "2"}`, false},
		{`not json`, false},
		{"", false},
	} {
		if got := ValidStore(makeStore(t, tc.marker)); got != tc.want {
			t.Errorf("ValidStore(%q) = %v, want %v", tc.marker, got, tc.want)
		}
	}
}

func TestStoreCacheTouchAndPrune(t *testing.T) {
	cache := &StoreCache{Path: filepath.Join(t.TempDir(), "memoir-ui", "stores.json")}
	if got := cache.List(); len(got) != 0 {
		t.Fatalf("empty cache List = %v", got)
	}
	a, b := makeStore(t, `{"schema":2}`), makeStore(t, `{"schema":2}`)
	gone := makeStore(t, `{"schema":2}`)
	for _, dir := range []string{a, gone, b, a} {
		if err := cache.Touch(dir); err != nil {
			t.Fatalf("Touch: %v", err)
		}
	}
	if got := cache.List(); !slices.Equal(got, []string{a, b, gone}) {
		t.Fatalf("List after Touch = %v", got)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(b, storeMarker), `{"schema":9}`)
	if got := cache.List(); !slices.Equal(got, []string{a}) {
		t.Fatalf("List after prune = %v", got)
	}
	if got := (&StoreCache{Path: cache.Path}).read(); !slices.Equal(got, []string{a}) {
		t.Fatalf("pruned cache not persisted: %v", got)
	}
}
