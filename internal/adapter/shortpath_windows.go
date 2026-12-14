//go:build windows

package adapter

import "golang.org/x/sys/windows"

// shortPath returns the 8.3 short form of an existing path (for example C:/PROGRA~1/...), which has no spaces.
func shortPath(p string) (string, error) {
	in, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, 1024)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	if err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:n]), nil
}
