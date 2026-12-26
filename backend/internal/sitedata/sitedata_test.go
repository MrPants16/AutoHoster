package sitedata

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureCreatesPrivateFolder(t *testing.T) {
	var dir string = t.TempDir()
	var store *Store
	var err error
	store, err = New(dir)
	if err != nil {
		t.Fatal(err)
	}
	var path string
	path, err = store.Ensure(12)
	if err != nil || path != filepath.Join(dir, "12") {
		t.Fatalf("Ensure: %q, %v", path, err)
	}
	var info fs.FileInfo
	info, err = os.Stat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm() != FolderMode {
		t.Errorf("folder: %v, %v", info, err)
	}
	// Ensure again keeps the content and resets the mode.
	if err = os.WriteFile(filepath.Join(path, "app.db"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0o755); err != nil { // #nosec G302 -- a wrong mode that Ensure must reset
		t.Fatal(err)
	}
	if _, err = store.Ensure(12); err != nil {
		t.Fatal(err)
	}
	info, _ = os.Stat(path)
	if info.Mode().Perm() != FolderMode {
		t.Errorf("mode not reset: %v", info.Mode())
	}
	if _, err = os.Stat(filepath.Join(path, "app.db")); err != nil {
		t.Errorf("Ensure lost data: %v", err)
	}
}

func TestEnsureRefusesBadPaths(t *testing.T) {
	var dir string = t.TempDir()
	var store *Store
	store, _ = New(dir)
	if _, err := store.Ensure(0); !errors.Is(err, ErrInvalidSite) {
		t.Errorf("site 0: %v", err)
	}
	if _, err := store.Path(0); !errors.Is(err, ErrInvalidSite) {
		t.Errorf("Path(0): %v", err)
	}
	// Something else in the folder's place.
	var outside string = t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "7")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "8"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, siteID := range []uint64{7, 8} {
		if _, err := store.Ensure(siteID); !errors.Is(err, ErrNotAFolder) {
			t.Errorf("Ensure(%d): %v", siteID, err)
		}
		if _, err := store.Size(context.Background(), siteID); !errors.Is(err, ErrNotAFolder) {
			t.Errorf("Size(%d): %v", siteID, err)
		}
	}
	if info, _ := os.Stat(outside); info.Mode().Perm() == FolderMode {
		t.Error("the symlink's target was changed")
	}
	// No data root at all.
	store, _ = New(filepath.Join(dir, "missing"))
	if _, err := store.Ensure(1); !errors.Is(err, ErrNoDataRoot) {
		t.Errorf("missing root: %v", err)
	}
	if _, err := New("relative"); err == nil {
		t.Error("relative data root accepted")
	}
}

func TestSize(t *testing.T) {
	var dir string = t.TempDir()
	var store *Store
	store, _ = New(dir)
	var size uint64
	var err error
	size, err = store.Size(context.Background(), 3)
	if err != nil || size != 0 {
		t.Errorf("missing folder: %d, %v", size, err)
	}
	var path string
	path, err = store.Ensure(3)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(path, "uploads", "2026"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "app.db"), make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "uploads", "2026", "a.jpg"), make([]byte, 234), 0o600); err != nil {
		t.Fatal(err)
	}
	// A symlink to a big file outside is not counted (and not followed).
	var outside string = t.TempDir()
	if err = os.WriteFile(filepath.Join(outside, "big"), make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.Join(outside, "big"), filepath.Join(path, "big")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(path, "dir-link")); err != nil {
		t.Fatal(err)
	}
	size, err = store.Size(context.Background(), 3)
	if err != nil || size != 1234 {
		t.Errorf("Size = %d, %v; want 1234", size, err)
	}
	var canceled context.Context
	var cancel context.CancelFunc
	canceled, cancel = context.WithCancel(context.Background())
	cancel()
	if _, err = store.Size(canceled, 3); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
}
