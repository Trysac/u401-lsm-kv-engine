package lsmkvengine

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// FileSystem abstracts OS file operations for testing crash durability.
type FileSystem interface {
	Create(name string) (File, error)
	OpenFile(name string, flag int, perm os.FileMode) (File, error)
	Remove(name string) error
	Rename(oldPath, newPath string) error
	ReadDir(name string) ([]os.DirEntry, error)
	MkdirAll(path string, perm os.FileMode) error
	Stat(name string) (os.FileInfo, error)
}

// File represents an open file within a FileSystem.
type File interface {
	io.Reader
	io.ReaderAt
	io.Writer
	io.Closer
	Sync() error
	Stat() (os.FileInfo, error)
}

// DirSyncer is implemented by a FileSystem that can make directory entries (creations, renames)
// durable. A FileSystem without it gets no such guarantee.
type DirSyncer interface {
	SyncDir(name string) error
}

// Locker is implemented by a FileSystem that can take an exclusive lock, returning ErrLocked while
// it is held. Open does not protect the directory on a FileSystem without it.
type Locker interface {
	Lock(name string) (io.Closer, error)
}

func syncDir(fs FileSystem, name string) error {
	if d, ok := fs.(DirSyncer); ok {
		return d.SyncDir(name)
	}
	return nil
}

// DefaultOSFS is standard OS-backed filesystem.
type DefaultOSFS struct{}

var DefaultFS FileSystem = &DefaultOSFS{}

func (DefaultOSFS) Create(name string) (File, error) {
	return os.Create(name)
}

func (DefaultOSFS) OpenFile(name string, flag int, perm os.FileMode) (File, error) {
	return os.OpenFile(name, flag, perm)
}

func (DefaultOSFS) Remove(name string) error {
	return os.Remove(name)
}

func (DefaultOSFS) Rename(oldPath, newPath string) error {
	return os.Rename(oldPath, newPath)
}

func (DefaultOSFS) ReadDir(name string) ([]os.DirEntry, error) {
	return os.ReadDir(name)
}

func (DefaultOSFS) MkdirAll(path string, perm os.FileMode) error {
	return os.MkdirAll(path, perm)
}

func (DefaultOSFS) Stat(name string) (os.FileInfo, error) {
	return os.Stat(name)
}

// SyncDir fsyncs a directory; it does nothing on Windows.
func (DefaultOSFS) SyncDir(name string) error {
	return syncOSDir(name)
}

// Lock takes an exclusive lock that the operating system releases if the process dies.
func (DefaultOSFS) Lock(name string) (io.Closer, error) {
	return lockFile(name)
}

// MemFS is an in-memory crash-injectable FileSystem for testing.
//
// It follows the strictest reading of POSIX: file contents survive a power cut only after
// File.Sync, and a file creation, rename or removal only after SyncDir on its directory.
type MemFS struct {
	mu      sync.RWMutex
	files   map[string]*memFileEntry // what running processes see
	durable map[string]*memFileEntry // what survives a power cut
	locks   map[string]*memLock
}

type memFileEntry struct {
	mu     sync.RWMutex
	data   []byte // current contents
	synced []byte // contents on stable storage
	lost   []span // ranges a failed sync dropped; they never reach storage
	isDir  bool
}

type span struct{ from, to int }

// persisted returns data as a sync would store it. The caller holds e.mu.
func (e *memFileEntry) persisted() []byte {
	out := append([]byte(nil), e.data...)
	for _, s := range e.lost {
		for i := s.from; i < s.to && i < len(out); i++ {
			out[i] = 0
		}
	}
	return out
}

// NewMemFS creates an in-memory mock filesystem.
func NewMemFS() *MemFS {
	return &MemFS{
		files:   make(map[string]*memFileEntry),
		durable: make(map[string]*memFileEntry),
		locks:   make(map[string]*memLock),
	}
}

func (m *MemFS) clean(path string) string {
	return filepath.Clean(path)
}

// Crash simulates a sudden power cut: unsynced bytes and directory changes are discarded, and the
// locks of the dead process are released. Handles opened before the crash no longer affect the FS.
func (m *MemFS) Crash() {
	m.crash(func(e *memFileEntry) []byte { return e.synced }, func(string) bool { return false })
}

// crash rebuilds the filesystem from stable storage. contents chooses what each file holds and
// reached reports whether a not-yet-synced directory change to path made it to disk anyway.
func (m *MemFS) crash(contents func(*memFileEntry) []byte, reached func(path string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	paths := make(map[string]bool)
	for p := range m.files {
		paths[p] = true
	}
	for p := range m.durable {
		paths[p] = true
	}
	ordered := make([]string, 0, len(paths))
	for p := range paths {
		ordered = append(ordered, p)
	}
	sort.Strings(ordered) // parents first, and a deterministic order for seeded tests

	after := make(map[string]*memFileEntry)
	for _, p := range ordered {
		e := m.durable[p]
		if m.files[p] != e && reached(p) {
			e = m.files[p]
		}
		if e == nil {
			continue
		}
		if parent := filepath.Dir(p); parent != p && parent != "." && filepath.Dir(parent) != parent {
			if d := after[parent]; d == nil || !d.isDir {
				continue // the directory itself did not survive
			}
		}
		e.mu.RLock()
		data := append([]byte(nil), contents(e)...)
		e.mu.RUnlock()
		after[p] = &memFileEntry{data: data, synced: append([]byte(nil), data...), isDir: e.isDir}
	}
	m.files = after
	m.durable = make(map[string]*memFileEntry, len(after))
	for p, e := range after {
		m.durable[p] = e
	}
	m.locks = make(map[string]*memLock)
}

// MkdirAll creates path and any missing parent.
func (m *MemFS) MkdirAll(path string, perm os.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for p := m.clean(path); p != "." && filepath.Dir(p) != p; p = filepath.Dir(p) {
		if e, ok := m.files[p]; ok {
			if !e.isDir {
				return &os.PathError{Op: "mkdir", Path: p, Err: os.ErrExist}
			}
			continue
		}
		m.files[p] = &memFileEntry{isDir: true}
	}
	return nil
}

// SyncDir makes the entries of the directory durable.
func (m *MemFS) SyncDir(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.clean(name)
	for p := range m.durable {
		if filepath.Dir(p) == d && p != d {
			delete(m.durable, p)
		}
	}
	for p, e := range m.files {
		if filepath.Dir(p) == d && p != d {
			m.durable[p] = e
		}
	}
	return nil
}

type memLock struct {
	fs   *MemFS
	path string
}

// Close releases the lock.
func (l *memLock) Close() error {
	l.fs.mu.Lock()
	defer l.fs.mu.Unlock()
	if l.fs.locks[l.path] == l {
		delete(l.fs.locks, l.path)
	}
	return nil
}

// Lock takes the exclusive lock named by path.
func (m *MemFS) Lock(name string) (io.Closer, error) {
	f, err := m.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.clean(name)
	if m.locks[p] != nil {
		return nil, ErrLocked
	}
	l := &memLock{fs: m, path: p}
	m.locks[p] = l
	return l, nil
}

// Create creates or truncates name.
func (m *MemFS) Create(name string) (File, error) {
	return m.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

// OpenFile opens name honoring O_CREATE, O_TRUNC and O_APPEND.
func (m *MemFS) OpenFile(name string, flag int, perm os.FileMode) (File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.clean(name)
	f, exists := m.files[p]
	if !exists {
		if flag&os.O_CREATE == 0 {
			return nil, os.ErrNotExist
		}
		f = &memFileEntry{}
		m.files[p] = f
	} else if flag&os.O_TRUNC != 0 {
		f.mu.Lock()
		f.data = nil
		f.lost = nil
		f.mu.Unlock()
	}
	return &memFileHandle{path: p, entry: f, appendOnly: flag&os.O_APPEND != 0}, nil
}

// Remove deletes name.
func (m *MemFS) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.clean(name)
	if _, exists := m.files[p]; !exists {
		return os.ErrNotExist
	}
	delete(m.files, p)
	return nil
}

// Rename atomically moves oldPath over newPath.
func (m *MemFS) Rename(oldPath, newPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	oldClean := m.clean(oldPath)
	newClean := m.clean(newPath)
	f, exists := m.files[oldClean]
	if !exists {
		return os.ErrNotExist
	}
	m.files[newClean] = f
	delete(m.files, oldClean)
	return nil
}

// ReadDir lists the entries of name, sorted.
func (m *MemFS) ReadDir(name string) ([]os.DirEntry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p := m.clean(name)
	var entries []os.DirEntry
	for fname, entry := range m.files {
		if filepath.Dir(fname) == p && fname != p {
			entries = append(entries, &memDirEntry{name: filepath.Base(fname), isDir: entry.isDir})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

// Stat describes name.
func (m *MemFS) Stat(name string) (os.FileInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p := m.clean(name)
	f, exists := m.files[p]
	if !exists {
		return nil, os.ErrNotExist
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return &memFileInfo{name: filepath.Base(p), size: int64(len(f.data)), isDir: f.isDir}, nil
}

type memFileHandle struct {
	mu         sync.Mutex
	path       string
	entry      *memFileEntry
	offset     int64
	appendOnly bool
	closed     bool
}

func (h *memFileHandle) Read(p []byte) (n int, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, os.ErrClosed
	}
	h.entry.mu.RLock()
	defer h.entry.mu.RUnlock()
	if h.offset >= int64(len(h.entry.data)) {
		return 0, io.EOF
	}
	n = copy(p, h.entry.data[h.offset:])
	h.offset += int64(n)
	return n, nil
}

func (h *memFileHandle) ReadAt(p []byte, off int64) (n int, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, os.ErrClosed
	}
	h.entry.mu.RLock()
	defer h.entry.mu.RUnlock()
	if off < 0 || off >= int64(len(h.entry.data)) {
		return 0, io.EOF
	}
	n = copy(p, h.entry.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (h *memFileHandle) Write(p []byte) (n int, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, os.ErrClosed
	}
	h.entry.mu.Lock()
	defer h.entry.mu.Unlock()
	if h.appendOnly {
		h.offset = int64(len(h.entry.data))
	}
	if gap := h.offset - int64(len(h.entry.data)); gap > 0 {
		h.entry.data = append(h.entry.data, make([]byte, gap)...)
	}
	written := copy(h.entry.data[h.offset:], p)
	h.entry.data = append(h.entry.data, p[written:]...)
	h.offset += int64(len(p))
	return len(p), nil
}

func (h *memFileHandle) Sync() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return os.ErrClosed
	}
	h.entry.mu.Lock()
	defer h.entry.mu.Unlock()
	h.entry.synced = h.entry.persisted()
	return nil
}

func (h *memFileHandle) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	return nil
}

func (h *memFileHandle) Stat() (os.FileInfo, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entry.mu.RLock()
	defer h.entry.mu.RUnlock()
	return &memFileInfo{name: filepath.Base(h.path), size: int64(len(h.entry.data)), isDir: h.entry.isDir}, nil
}

type memFileInfo struct {
	name  string
	size  int64
	isDir bool
}

func (m *memFileInfo) Name() string       { return m.name }
func (m *memFileInfo) Size() int64        { return m.size }
func (m *memFileInfo) Mode() os.FileMode  { return 0o666 }
func (m *memFileInfo) ModTime() time.Time { return time.Time{} }
func (m *memFileInfo) IsDir() bool        { return m.isDir }
func (m *memFileInfo) Sys() any           { return nil }

type memDirEntry struct {
	name  string
	isDir bool
}

func (d *memDirEntry) Name() string      { return d.name }
func (d *memDirEntry) IsDir() bool       { return d.isDir }
func (d *memDirEntry) Type() os.FileMode { return 0 }
func (d *memDirEntry) Info() (os.FileInfo, error) {
	return &memFileInfo{name: d.name, isDir: d.isDir}, nil
}

// ReadAll reads all bytes from a file in fs.
func ReadAll(fs FileSystem, path string) ([]byte, error) {
	f, err := fs.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var buf bytes.Buffer
	_, err = io.Copy(&buf, f)
	return buf.Bytes(), err
}
