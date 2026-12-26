package lsmkvengine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strings"
	"sync"
)

// manifestVersion starts the first line of MANIFEST, followed by the CRC32C of the JSON after it.
// Earlier versions wrote the JSON alone.
const manifestVersion = "LSMMANIFEST2"

// ManifestState tracks versioning, active sstables across levels, and next IDs.
type ManifestState struct {
	NextFileID uint64           `json:"next_file_id"`
	Levels     map[int][]uint64 `json:"levels"`
	// WALCreated records that CURRENT.wal was durably created, so its absence means it was lost.
	WALCreated bool `json:"wal_created,omitempty"`
}

func (s ManifestState) clone() ManifestState {
	levels := make(map[int][]uint64, len(s.Levels))
	for k, v := range s.Levels {
		levels[k] = append([]uint64(nil), v...)
	}
	s.Levels = levels
	return s
}

// validate rejects a state the engine never writes: it loads levels 0 and 1, and every table has
// its own ID, handed out before NextFileID.
func (s ManifestState) validate() error {
	if s.NextFileID == 0 {
		return errors.New("next_file_id is 0")
	}
	seen := make(map[uint64]bool)
	for level, ids := range s.Levels {
		if level != 0 && level != 1 {
			return fmt.Errorf("unknown level %d", level)
		}
		for _, id := range ids {
			if id == 0 || id >= s.NextFileID || seen[id] {
				return fmt.Errorf("invalid or repeated table id %d", id)
			}
			seen[id] = true
		}
	}
	return nil
}

func manifestHeader(body []byte) string {
	return fmt.Sprintf("%s %08x\n", manifestVersion, crc32.Checksum(body, crc32Table))
}

func encodeManifest(state ManifestState) ([]byte, error) {
	body, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return append([]byte(manifestHeader(body)), body...), nil
}

// decodeManifest verifies and parses a non-empty MANIFEST. legacy reports the format without
// checksum, which is accepted only byte for byte as it was written.
func decodeManifest(data []byte) (state ManifestState, legacy bool, err error) {
	body := data
	if data[0] == '{' {
		legacy = true
	} else {
		body = data[bytes.IndexByte(data, '\n')+1:]
		if string(data[:len(data)-len(body)]) != manifestHeader(body) {
			return state, false, errors.New("unknown format version or checksum mismatch")
		}
	}
	if err := json.Unmarshal(body, &state); err != nil {
		return state, legacy, err
	}
	canonical, err := json.Marshal(state)
	if err != nil {
		return state, legacy, err
	}
	if !bytes.Equal(canonical, body) || (legacy && state.WALCreated) {
		return state, legacy, errors.New("unexpected fields or encoding")
	}
	if legacy && len(state.Levels[1]) > 1 {
		// Compaction always left one table there; one damaged bit turns level 0 into this.
		return state, legacy, errors.New("more than one table in level 1")
	}
	return state, legacy, state.validate()
}

// Manifest manages durable tracking of levels and sstable file numbers. Every change is written to
// a new file, synced, renamed over MANIFEST and made durable with a directory sync; the state in
// memory changes only if all of that succeeded.
type Manifest struct {
	mu     sync.Mutex
	fs     FileSystem
	dir    string
	state  ManifestState
	legacy bool // MANIFEST on disk has no checksum: an earlier version wrote it
}

// OpenManifest loads or initializes the manifest file. A damaged manifest, or one that is missing
// or empty in a directory that holds data, returns a corrupt_manifest error.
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
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return nil, newLSMError("corrupt_manifest", "unable to read manifest", err)
	}
	if len(data) == 0 {
		// A database has its manifest before its first table: tables without one mean it was lost.
		// An empty one is never written, so a log with records makes it damage too.
		if err := m.requireNoData(!missing); err != nil {
			return nil, err
		}
		if err := m.save(m.state); err != nil {
			return nil, err
		}
		return m, nil
	}

	state, legacy, err := decodeManifest(data)
	if err != nil {
		return nil, newLSMError("corrupt_manifest", "invalid manifest", err)
	}
	if state.Levels == nil {
		state.Levels = make(map[int][]uint64)
	}
	m.state, m.legacy = state, legacy
	return m, nil
}

func (m *Manifest) requireNoData(checkLog bool) error {
	entries, err := m.fs.ReadDir(m.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sst") || strings.HasSuffix(e.Name(), orphanSuffix) {
			return newLSMError("corrupt_manifest", "manifest is missing or empty but sstables exist", nil)
		}
	}
	if !checkLog {
		return nil
	}
	info, err := m.fs.Stat(m.dir + "/CURRENT.wal")
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.Size() > 0:
		return newLSMError("corrupt_manifest", "manifest is empty but the log has data", nil)
	}
	return nil
}

func (m *Manifest) save(state ManifestState) error {
	data, err := encodeManifest(state)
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
	m.state, m.legacy = next, false
	return nil
}

// markWAL records that the log exists. A legacy manifest is left as it is until its next change.
func (m *Manifest) markWAL() error {
	m.mu.Lock()
	recorded := m.state.WALCreated
	if m.legacy {
		m.state.WALCreated = true
		recorded = true
	}
	m.mu.Unlock()
	if recorded {
		return nil
	}
	return m.update(func(s *ManifestState) { s.WALCreated = true })
}

func (m *Manifest) walCreated() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.WALCreated
}

func (m *Manifest) isLegacy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.legacy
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

// AddSSTable adds a table to level. Open accepts levels 0 and 1 and IDs handed out by AllocFileID.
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
		n, err := f.Write(data)
		if err == nil && n != len(data) {
			err = io.ErrShortWrite
		}
		if err != nil {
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
