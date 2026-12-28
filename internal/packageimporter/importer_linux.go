package packageimporter

import (
	"errors"

	"golang.org/x/sys/unix"
)

func exchangeAtomically(oldpath, newpath string) error {
	// See the renameat2(2) manpage:
	//
	// RENAME_EXCHANGE atomically exchanges oldpath and newpath.
	//
	// AT_FDCWD means: interpret paths as relative to
	// the current working directory of the calling process.
	err := unix.Renameat2(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, unix.RENAME_EXCHANGE)
	if errors.Is(err, unix.ENOENT) {
		// There is no old index, so RENAME_EXCHANGE fails
		// (it requires both paths to exist).
		// Rename the new index into place using RENAME_NOREPLACE,
		// which will return an error if an index suddenly appeared
		// in between the -ENOENT and our next renameat2.
		err = unix.Renameat2(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, unix.RENAME_NOREPLACE)
	}
	return err
}
