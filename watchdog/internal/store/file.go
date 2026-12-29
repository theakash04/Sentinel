package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// File is a store in a local file. The version is a hash of the content. The
// check and the write are atomic within one process only, so run one instance.
type File struct {
	path string
	mu   sync.Mutex
}

// NewFile returns a store in the file at path; it is created by the first Save.
func NewFile(path string) *File { return &File{path: path} }

func (f *File) String() string { return f.path }

// Load implements Store.
func (f *File) Load(context.Context) ([]byte, string, error) {
	b, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) || err == nil && len(b) == 0 {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:]), nil
}

// Save implements Store.
func (f *File) Save(ctx context.Context, data []byte, version string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, current, err := f.Load(ctx); err != nil {
		return err
	} else if current != version {
		return ErrConflict
	}
	return writeFile(f.path, data)
}

// writeFile replaces a file so that a crash or power cut leaves either the old
// or the new content, never half of it.
func writeFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync() // or the rename may reach the disk before the content
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
