package persistence

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

func WriteJSON(path string, value any, directoryMode os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, directoryMode); err != nil {
		return err
	}
	handle, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer handle.Close()
	return replaceAndSync(path, append(data, '\n'), func() error { return syncDirectory(handle) })
}

func replaceAndSync(path string, data []byte, syncDir func() error) error {
	// Keep the previous inode available without creating a second named copy
	// of potentially sensitive state or reading it on every successful save.
	var previous io.Reader
	file, err := os.Open(path)
	if err == nil {
		defer file.Close()
		previous = file
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := replace(path, bytes.NewReader(data)); err != nil {
		return err
	}
	if err := syncDir(); err != nil {
		if restoreErr := restore(path, previous, syncDir); restoreErr != nil {
			return fmt.Errorf("sync %s after replacement: %w; previous disk state unconfirmed, manual recovery required: %w", path, err, restoreErr)
		}
		return fmt.Errorf("sync %s after replacement (previous state restored): %w", path, err)
	}
	return nil
}

// Backup captures the exact file or its absence for a single multi-file commit.
func Backup(path string) (func() error, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	existed := err == nil
	return func() error {
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer dir.Close()
		var previous io.Reader
		if existed {
			previous = bytes.NewReader(data)
		}
		if err := restore(path, previous, func() error { return syncDirectory(dir) }); err != nil {
			return fmt.Errorf("restore %s: %w", path, err)
		}
		return nil
	}, nil
}

func restore(path string, previous io.Reader, syncDir func() error) error {
	if previous == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if err := replace(path, previous); err != nil {
		return err
	}
	return syncDir()
}

func replace(path string, data io.Reader) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	defer temporary.Close()
	if _, err := io.Copy(temporary, data); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

// syncDirectory makes the rename durable across a crash. Platforms or
// filesystems that cannot sync directories report EINVAL and are tolerated.
func syncDirectory(handle *os.File) error {
	if err := handle.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}
