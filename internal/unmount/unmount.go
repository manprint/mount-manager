//go:build linux

// Package unmount provides FUSE mount detach and abort helpers (linux only).
package unmount

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// ConnectionsDir is the base directory for fusectl connections; overridable
// in tests.
var ConnectionsDir = "/sys/fs/fuse/connections"

// AbortConnection writes "1" to the abort file of the FUSE connection of
// device dev (see mountinfo.Entry.Dev). A missing connection (already gone)
// is not an error.
func AbortConnection(dev uint64) error {
	path := filepath.Join(ConnectionsDir, strconv.FormatUint(dev, 10), "abort")
	err := os.WriteFile(path, []byte("1"), 0)
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("abort fuse connection %d: %w", dev, err)
}

// umountNoFollow is UMOUNT_NOFOLLOW from linux/fs.h (not in package syscall).
const umountNoFollow = 0x8

// unmountFn is syscall.Unmount, overridable in tests.
var unmountFn = syscall.Unmount

// Detach performs a lazy unmount (MNT_DETACH) of path. UMOUNT_NOFOLLOW keeps
// a last path component swapped for a symlink from redirecting the unmount
// to another mount.
func Detach(path string) error {
	return classify(unmountFn(path, syscall.MNT_DETACH|umountNoFollow), path)
}

// classify translates a raw Unmount error into a package error, treating
// "already unmounted" conditions as success.
func classify(err error, path string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOENT) {
		return nil
	}
	if errors.Is(err, syscall.EPERM) {
		return fmt.Errorf("detach %s: permission denied (root required): %w", path, err)
	}
	return fmt.Errorf("detach %s: %w", path, err)
}
