package lsmkvengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// ManifestState tracks versioning, active sstables across levels, and next IDs.
type ManifestState struct {
	NextFileID uint64           `json:"next_file_id"`
	Levels     map[int][]uint64 `json:"levels"`
}

func (s ManifestState) clone() ManifestState {
	levels := make(map[int][]uint64, len(s.Levels))
	for k, v := range s.Levels {
		levels[k] = append([]uint64(nil), v...)
	}
	return ManifestState{NextFileID: s.NextFileID, Levels: levels}
}

// Manifest manages durable tracking of levels and sstable file numbers. Every change is written to
// a new file, synced, renamed over MANIFEST and made durable with a directory sync; the state in
// memory changes only if all of that succeeded.
type Manifest struct {
	mu    sync.Mutex
	fs    FileSystem
	dir   string
	state ManifestState
}

// OpenManifest loads or initializes the manifest file.
func OpenManifest(fs FileSystem, dir string) (*Manifest, error) {
	mPath := fmt.Sprintf("%s/MANIFEST", dir)
	m := &Manifest{
		fs:  fs,
		dir: dir,
		state: ManifestState{
			NextFileID: 1,
			Levels:     make(map[int][]uint64),
		},
	}

	data, err := ReadAll(fs, mPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, newLSMError("corrupt_manifest", "unable to read manifest", err)
		}
		// A database has its manifest before its first table: tables without one mean it was lost.
		entries, derr := fs.ReadDir(dir)
		if derr != nil && !errors.Is(derr, os.ErrNotExist) {
			return nil, derr
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".sst") {
				return nil, newLSMError("corrupt_manifest", "manifest is missing but sstables exist", nil)
			}
		}
		if err := m.save(m.state); err != nil {
			return nil, err
		}
		return m, nil
	}

	if len(data) > 0 {
		if err := json.Unmarshal(data, &m.state); err != nil {
			return nil, newLSMError("corrupt_manifest", "manifest json unmarshal failed", err)
		}
		if m.state.Levels == nil {
			m.state.Levels = make(map[int][]uint64)
		}
	}
	return m, nil
}

func (m *Manifest) save(state ManifestState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmpPath := fmt.Sprintf("%s/MANIFEST.tmp", m.dir)
	if err := writeFileSync(m.fs, tmpPath, data); err != nil {
		return err
	}
	if err := m.fs.Rename(tmpPath, fmt.Sprintf("%s/MANIFEST", m.dir)); err != nil {
		return err
	}
	return syncDir(m.fs, m.dir)
}

func (m *Manifest) update(change func(*ManifestState)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.state.clone()
	change(&next)
	if err := m.save(next); err != nil {
		return err
	}
	m.state = next
	return nil
}

// AllocFileID durably reserves the next file ID.
func (m *Manifest) AllocFileID() (uint64, error) {
	var id uint64
	err := m.update(func(s *ManifestState) {
		id = s.NextFileID
		s.NextFileID++
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// AddSSTable adds a table to level.
func (m *Manifest) AddSSTable(level int, id uint64) error {
	return m.update(func(s *ManifestState) { s.Levels[level] = append(s.Levels[level], id) })
}

// ReplaceLevel replaces tables in a level with new tables.
func (m *Manifest) ReplaceLevel(level int, newTables []uint64) error {
	return m.ReplaceLevels(map[int][]uint64{level: newTables})
}

// ReplaceLevels replaces the tables of every level present in levels in one atomic change.
func (m *Manifest) ReplaceLevels(levels map[int][]uint64) error {
	return m.update(func(s *ManifestState) {
		for level, tables := range levels {
			s.Levels[level] = append([]uint64(nil), tables...)
		}
	})
}

// GetLevels returns a clone of current levels.
func (m *Manifest) GetLevels() map[int][]uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.clone().Levels
}

func (m *Manifest) nextFileID() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.NextFileID
}

// writeFileSync creates path with data and syncs its contents (not its directory entry).
func writeFileSync(fs FileSystem, path string, data []byte) error {
	f, err := fs.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	if len(data) > 0 {
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
