package lsmkvengine

import (
	"bytes"
	"math/rand"
)

// CrashTorn is a power cut where the disk got part of the way: each file keeps a random prefix of
// its unsynced bytes and each pending directory change may or may not have reached storage.
func (m *MemFS) CrashTorn(r *rand.Rand) {
	m.crash(func(e *memFileEntry) []byte {
		now := e.persisted()
		if bytes.HasPrefix(now, e.synced) {
			return now[:len(e.synced)+r.Intn(len(now)-len(e.synced)+1)]
		}
		if r.Intn(2) == 0 {
			return e.synced
		}
		return now[:r.Intn(len(now)+1)]
	}, func(string) bool { return r.Intn(2) == 0 })
}

// FailSync models a failed fsync: the dirty bytes of name stay readable but never reach storage.
func (m *MemFS) FailSync(name string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if e := m.files[m.clean(name)]; e != nil {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.lost = append(e.lost, span{len(e.synced), len(e.data)})
	}
}
