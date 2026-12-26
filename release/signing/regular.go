package signing

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Signing inputs are extracted artifacts in caller-owned, quiescent directories.
// Root-relative opens and identity checks guard against re-targeting and special
// files, not against a privileged writer changing an already-open inode.
const maxSigningJSON = 4 << 20

func openPhysicalRoot(dir string) (*os.Root, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("root must be a physical directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(info, after) || !after.IsDir() {
		_ = root.Close()
		return nil, fmt.Errorf("root directory identity changed")
	}
	return root, nil
}

type regularInput struct {
	file *os.File
	info os.FileInfo
	root *os.Root
	name string
}

func (r regularInput) check() error {
	fd, err := r.file.Stat()
	if err != nil {
		return err
	}
	parts := strings.Split(r.name, "/")
	for i := 1; i < len(parts); i++ {
		info, err := r.root.Lstat(filepath.FromSlash(strings.Join(parts[:i], "/")))
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("regular file parent identity changed")
		}
	}
	named, err := r.root.Lstat(filepath.FromSlash(r.name))
	if err != nil {
		return err
	}
	for _, current := range []os.FileInfo{fd, named} {
		if !current.Mode().IsRegular() || !os.SameFile(r.info, current) || current.Size() != r.info.Size() || !current.ModTime().Equal(r.info.ModTime()) {
			return fmt.Errorf("regular file identity, size or modification changed")
		}
	}
	return nil
}

func openRegularInput(root *os.Root, name string, limit int64, expected os.FileInfo) (regularInput, error) {
	clean, err := validateLocalRelPath(name)
	if err != nil {
		return regularInput{}, err
	}
	// Anchor each directory separately. Refuse even intra-root symlink parents.
	parent := root
	// Only the current descendant root is owned here. The caller's root
	// and, on success, the opened leaf file remain the caller's responsibility.
	defer func() {
		if parent != root {
			_ = parent.Close()
		}
	}()
	parts := strings.Split(clean, "/")
	for _, part := range parts[:len(parts)-1] {
		before, err := parent.Lstat(part)
		if err != nil {
			return regularInput{}, err
		}
		if !before.IsDir() {
			return regularInput{}, fmt.Errorf("regular file parent must be a physical directory")
		}
		next, err := parent.OpenRoot(part)
		if err != nil {
			return regularInput{}, err
		}
		after, err := next.Stat(".")
		if err != nil || !os.SameFile(before, after) || !after.IsDir() {
			_ = next.Close()
			return regularInput{}, fmt.Errorf("regular file parent identity changed")
		}
		if parent != root {
			_ = parent.Close()
		}
		parent = next
	}
	leaf := filepath.Base(filepath.FromSlash(clean))
	info, err := parent.Lstat(leaf)
	if err != nil {
		return regularInput{}, err
	}
	if !info.Mode().IsRegular() {
		return regularInput{}, fmt.Errorf("input must be a regular non-symlink file")
	}
	if info.Size() < 0 || info.Size() > limit {
		return regularInput{}, fmt.Errorf("regular file size outside allowed bounds")
	}
	if expected != nil && (!os.SameFile(expected, info) || expected.Size() != info.Size() || !expected.ModTime().Equal(info.ModTime())) {
		return regularInput{}, fmt.Errorf("inventory file identity changed")
	}
	f, err := parent.OpenFile(leaf, regularReadFlags, 0)
	if err != nil {
		return regularInput{}, err
	}
	r := regularInput{file: f, info: info, root: root, name: clean}
	if err := r.check(); err != nil {
		_ = f.Close()
		return regularInput{}, err
	}
	return r, nil
}

func (r regularInput) readAll() ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r.file, r.info.Size()+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != r.info.Size() {
		return nil, fmt.Errorf("regular file size changed during read")
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	return data, nil
}

func (r regularInput) hash() (string, error) {
	if _, err := r.file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r.file, r.info.Size()+1))
	if err != nil {
		return "", err
	}
	if n != r.info.Size() {
		return "", fmt.Errorf("regular file size changed during hash")
	}
	if err := r.check(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func readRegularRoot(root *os.Root, name string, limit int64) ([]byte, error) {
	r, err := openRegularInput(root, name, limit, nil)
	if err != nil {
		return nil, err
	}
	defer r.file.Close()
	return r.readAll()
}

// ReadSigningJSON reads only bounded JSON bytes from an anchored regular file.
// Parsing and semantic policy validation remain the caller's responsibility.
func ReadSigningJSON(dir, name string) ([]byte, error) {
	root, err := openPhysicalRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return readRegularRoot(root, name, maxSigningJSON)
}

func openPathRegular(name string, limit int64) (regularInput, func(), error) {
	root, err := openPhysicalRoot(filepath.Dir(name))
	if err != nil {
		return regularInput{}, nil, err
	}
	r, err := openRegularInput(root, filepath.Base(name), limit, nil)
	if err != nil {
		_ = root.Close()
		return regularInput{}, nil, err
	}
	return r, func() { _ = r.file.Close(); _ = root.Close() }, nil
}
