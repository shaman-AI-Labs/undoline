//go:build !windows

package adapter

import "errors"

func shortPath(string) (string, error) { return "", errors.New("short paths exist only on Windows") }
