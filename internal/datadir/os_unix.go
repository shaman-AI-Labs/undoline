//go:build unix

package datadir

import (
	"fmt"
	"io/fs"
	"syscall"
)

func freeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// checkPrivate refuses a data directory that other users can read or write.
func checkPrivate(path string, fi fs.FileInfo) error {
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("data directory %s has mode %o; it must not be accessible to other users (chmod 700)", path, fi.Mode().Perm())
	}
	return nil
}
