// Package atomicfile writes a file atomically: a reader sees either the old
// contents or the new, never a partial write. It is shared by the config
// persister, the certificate writer and the service installer, which need the
// same durable-replace semantics.
package atomicfile

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"syscall"
)

// Write writes data to path via a temp file in the same directory followed by
// an atomic rename. The contents are fsynced before the rename and the
// directory after it, so the replacement survives a power cut: without the
// directory sync, ext4 can lose the rename itself and come back with the old
// file.
// If path is a symlink, its target is rewritten rather than replaced with a
// regular file, so an operator's symlinked config or certificate path survives.
func Write(path string, data []byte, perm os.FileMode) error {
	target, err := ResolvePath(path)
	if err != nil {
		return err
	}
	return write(target, data, perm, true)
}

// ResolvePath returns the path Write will update. Only the final file may
// be missing. For a missing or inaccessible parent, also return the best
// available target path so the lock stays with the target.
func ResolvePath(path string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved, nil
	}

	// Both a dangling link and its missing target report ENOENT. Lstat
	// distinguishes them. Bound the walk in case the links change under us.
	const maxLinks = 40
	for hops := 0; ; hops++ {
		dir, base := filepath.Split(path)
		info, err := os.Lstat(path)
		if err != nil && base != "" {
			if dir != "" {
				parent, perr := filepath.EvalSymlinks(dir)
				if perr != nil {
					return path, perr
				}
				path = filepath.Join(parent, base)
			}
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
			return path, err
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return filepath.EvalSymlinks(path)
		}
		if hops >= maxLinks {
			return "", &os.PathError{Op: "resolve", Path: path, Err: syscall.ELOOP}
		}
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		path = target
		if !filepath.IsAbs(target) {
			// Split retains the separator. Join would collapse a symlink
			// followed by ".." before the filesystem can resolve it.
			path = dir + target
		}
	}
}

// Replace is Write for a path whose existing entry must not be trusted: it
// replaces the directory entry at path itself with a new regular file owned by
// the caller (its group can come from a setgid directory). A symlink at path
// is replaced, not followed, and the old file's owner is not carried over, so
// an entry planted by someone who can write the directory can neither
// redirect the write to a file of their choosing nor keep ownership of what
// is written. Symlinks in the directories above path are still followed.
func Replace(path string, data []byte, perm os.FileMode) error {
	return write(path, data, perm, false)
}

func write(target string, data []byte, perm os.FileMode, keepOwner bool) error {
	dir := filepath.Dir(target)
	f, err := os.CreateTemp(dir, "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }() // no-op once the rename has consumed tmp
	// Preserve the existing file's ownership so a privileged writer (an admin
	// running a CLI command under sudo) does not silently re-home a
	// service-user-owned config or certificate to root and lock the service out
	// of its own files. Best-effort: on a first write there is nothing to match,
	// and on a filesystem without ownership the chown is moot. This runs BEFORE
	// Chmod because a chown clears the setuid/setgid bits for a non-root caller,
	// which would silently strip a mode the caller requested via perm.
	if keepOwner {
		preserveOwner(f, target)
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	SyncDir(dir)
	return nil
}

// SyncDir fsyncs dir so a rename into it, or a removal from it, is durable.
// Write calls it itself; a caller that renames or removes files on its own (the
// certificate pair commit, a pin marker removal) calls it after the last such
// change. It is best effort and returns nothing: the change is already in
// place, and failing now would tell the caller its change did not happen when
// it did (a config PATCH would answer 500 over a file that already holds the
// new config). A failure is logged instead, so a change that may not survive a
// power cut is still visible. Some filesystems cannot sync a directory at all
// and return EINVAL; that is expected and not logged.
func SyncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		// err (an *os.PathError) already names the directory.
		log.Printf("atomicfile: directory sync skipped: %v (the change is in place but may not survive a power cut)", err)
		return
	}
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		log.Printf("atomicfile: directory sync failed: %v (the change is in place but may not survive a power cut)", err)
	}
	_ = d.Close()
}
