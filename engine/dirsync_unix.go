//go:build unix

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// syncDirStrict is syncDir reporting a failure, for a caller that must not
// go on without the entry durable. A filesystem that cannot sync a directory
// at all (EINVAL, ENOTSUP) has nothing more to make durable.
func syncDirStrict(path string) error {
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return nil
}

// dirSyncs says a directory's entries are made durable by syncing it.
const dirSyncs = true
