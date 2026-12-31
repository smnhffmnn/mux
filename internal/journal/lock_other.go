//go:build !unix && !windows

package journal

import (
	"errors"
	"os"
)

// Platforms without file locks run unlocked: a single process still writes
// whole lines, and a rotation concurrent with another process may lose the
// lines written while it copies.
func tryLock(*os.File, bool) (bool, error) {
	return false, errors.New("file locks are not supported on this platform")
}

func unlock(*os.File) {}
