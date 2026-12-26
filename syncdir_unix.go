//go:build !windows

package lsmkvengine

import (
	"errors"
	"os"
)

// syncOSDir fsyncs a directory so that creations and renames inside it survive a power cut.
func syncOSDir(name string) error {
	d, err := os.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
