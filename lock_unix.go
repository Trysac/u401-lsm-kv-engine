//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package lsmkvengine

import (
	"errors"
	"io"
	"os"
	"syscall"
)

// lockFile takes an exclusive flock on name. The kernel drops it when the process dies, and it
// also excludes a second open of the same file inside this process.
func lockFile(name string) (io.Closer, error) {
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return f, nil
}
