//go:build windows

package datadir

import (
	"io/fs"

	"golang.org/x/sys/windows"
)

func freeBytes(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil {
		return 0, err
	}
	return free, nil
}

// checkPrivate is a no-op on Windows: access is governed by ACLs, and the default location under
// %LOCALAPPDATA% is private to the user. Unix permission bits reported by Go there carry no meaning.
func checkPrivate(string, fs.FileInfo) error { return nil }
