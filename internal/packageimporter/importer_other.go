//go:build !linux

package packageimporter

import (
	"golang.org/x/sys/unix"
)

func exchangeAtomically(oldpath, newpath string) error {
	return unix.EINVAL
}
