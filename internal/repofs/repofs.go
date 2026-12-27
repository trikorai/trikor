// Package repofs reads and writes files inside a repository checkout without ever leaving it.
// Every access goes through os.Root, so "..", absolute paths and symlinks that point outside the
// checkout are refused: a repository cannot make trikor touch files elsewhere on the machine.
// Symlinks that stay inside the checkout keep working.
package repofs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// errOutside is returned for any path that would leave the repository.
var errOutside = errors.New("outside the repository")

func open(root string) (*os.Root, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open repository %s: %w", root, err)
	}
	return r, nil
}

// clean maps os.Root's escape errors to one clear message.
func clean(rel string, err error) error {
	if err == nil {
		return nil
	}
	if filepath.IsAbs(rel) || !filepath.IsLocal(filepath.Clean(rel)) || isEscape(err) {
		return fmt.Errorf("%s: %w", rel, errOutside)
	}
	return err
}

// isEscape reports os.Root's refusal of a path (or symlink) that leaves the root.
func isEscape(err error) bool {
	var pe *fs.PathError
	return errors.As(err, &pe) && pe.Err != nil && pe.Err.Error() == "path escapes from parent"
}

// ReadFile reads rel (relative to root).
func ReadFile(root, rel string) ([]byte, error) {
	r, err := open(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	b, err := r.ReadFile(rel)
	return b, clean(rel, err)
}

// WriteFile writes rel (relative to root), keeping an existing file's mode (new files: 0644).
// Parent directories must exist.
func WriteFile(root, rel string, b []byte) error {
	r, err := open(root)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	mode := os.FileMode(0o644)
	if st, err := r.Stat(rel); err == nil {
		mode = st.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return clean(rel, err)
	}
	return clean(rel, r.WriteFile(rel, b, mode))
}

// Exists reports whether rel exists inside root (following in-repo symlinks).
func Exists(root, rel string) (bool, error) {
	r, err := open(root)
	if err != nil {
		return false, err
	}
	defer func() { _ = r.Close() }()
	if _, err := r.Stat(rel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, clean(rel, err)
	}
	return true, nil
}

// Check refuses rel when it, or (for a file that does not exist yet) its directory, resolves
// outside root. A path that does not exist at all is not an escape: readers and writers report it.
func Check(root, rel string) error {
	if filepath.IsAbs(rel) || !filepath.IsLocal(filepath.Clean(rel)) {
		return fmt.Errorf("%s: %w", rel, errOutside)
	}
	r, err := open(root)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	for p := rel; ; p = filepath.Dir(p) {
		_, err := r.Stat(p)
		if err == nil || p == "." {
			return nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return clean(rel, err)
		}
	}
}

// IsSymlink reports a directory entry that is a symlink. Walks of a repository skip them: a
// symlink is not a file of the repository and may point anywhere.
func IsSymlink(d fs.DirEntry) bool { return d.Type()&fs.ModeSymlink != 0 }

// CheckTree refuses dir when a symlink anywhere under it resolves outside dir. Tools that read a
// whole directory (helm template, kubectl kustomize) follow symlinks themselves, so they run
// only on a tree that cannot lead them out. Links that dangle are not an escape.
func CheckTree(dir string) error {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil // nothing to walk: the tool reports the missing directory itself
	}
	r, err := open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !IsSymlink(d) {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if _, err := r.Stat(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("symlink %s leads %w", rel, errOutside)
		}
		return nil
	})
}
