package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteCreatesAndOverwrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.txt")
	if err := Write(path, []byte("first"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "first" {
		t.Errorf("content = %q, want first", got)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("perm = %v, want 0600", fi.Mode().Perm())
	}
	// Overwrite atomically.
	if err := Write(path, []byte("second"), 0o600); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	got, _ = os.ReadFile(path)
	if string(got) != "second" {
		t.Errorf("content after overwrite = %q, want second", got)
	}
	// No temp files must be left behind in the directory.
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("directory has %d entries, want 1 (no leftover temp files)", len(entries))
	}
}

func TestWritePreservesSymlink(t *testing.T) {
	dir := t.TempDir()
	realPath := filepath.Join(dir, "real.txt")
	link := filepath.Join(dir, "link.txt")
	if err := Write(realPath, []byte("v1"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.Symlink(realPath, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := Write(link, []byte("v2"), 0o600); err != nil {
		t.Fatalf("write via link: %v", err)
	}
	// The link must survive as a symlink and the real file carry the update.
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Error("Write replaced the symlink with a regular file")
	}
	got, _ := os.ReadFile(realPath)
	if string(got) != "v2" {
		t.Errorf("real file = %q, want v2", got)
	}
}

func TestReplaceDoesNotFollowSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "bin")
	if err := os.Symlink(victim, p); err != nil {
		t.Fatal(err)
	}
	if err := Replace(p, []byte("new"), 0o755); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("link target = %q, want it untouched (keep)", b)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o755 {
		t.Errorf("replaced entry mode = %v, want a regular file with 0755", fi.Mode())
	}
	if b, _ := os.ReadFile(p); string(b) != "new" {
		t.Errorf("content = %q, want new", b)
	}
}

func TestWriteLeavesUnresolvableLinkIntact(t *testing.T) {
	t.Parallel()
	for _, dest := range []string{"missing/file", "loop", "missing/"} {
		t.Run(dest, func(t *testing.T) {
			t.Parallel()
			link := filepath.Join(t.TempDir(), "loop")
			if err := os.Symlink(dest, link); err != nil {
				t.Fatal(err)
			}
			if err := Write(link, []byte("first"), 0o600); err == nil {
				t.Error("write succeeded with an unresolvable target")
			}
			if got, err := os.Readlink(link); err != nil || got != dest {
				t.Errorf("link = %q, %v, want %q", got, err, dest)
			}
		})
	}
}

func TestReplaceDanglingLink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("missing", link); err != nil {
		t.Fatal(err)
	}
	if err := Replace(link, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(link); err != nil || string(got) != "new" {
		t.Errorf("replacement = %q, %v, want new", got, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("target stat = %v, want absent", err)
	}
}
