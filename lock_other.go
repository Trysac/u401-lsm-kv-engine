//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly && !windows

package lsmkvengine

import (
	"io"
	"path/filepath"
	"sync"
)

var held sync.Map

type processLock string

func (l processLock) Close() error {
	held.Delete(string(l))
	return nil
}

// lockFile on this platform only excludes a second open inside the same process.
func lockFile(name string) (io.Closer, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	if _, taken := held.LoadOrStore(abs, true); taken {
		return nil, ErrLocked
	}
	return processLock(abs), nil
}
