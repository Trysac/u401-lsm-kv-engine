package lsmkvengine

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// Size limit defaults.
const (
	MaxKeyBytes     = 1<<16 - 1       // 65535, the largest length the file formats hold
	MaxValueBytes   = 4 * 1024 * 1024 // 4 MiB
	MaxBatchBytes   = 64 << 20        // 64 MiB of encoded operations in one Write
	DefaultMemtable = 4 * 1024 * 1024 // 4 MiB
)

// walFlushFactor bounds the log: overwriting and deleting the same keys does not grow the
// memtable, so it is also flushed once the log reaches this many times MemtableBytes.
const walFlushFactor = 4

// orphanSuffix is appended to a table set aside instead of removed.
const orphanSuffix = ".orphan"

// SyncPolicy controls fsync durability on writes. Under every policy a Batch is recovered whole or
// not at all, and recovery yields the writes in order up to some point, never with holes.
type SyncPolicy int

const (
	// SyncAlways fsyncs before a write returns: a write that returned nil survives a power cut.
	SyncAlways SyncPolicy = iota
	// SyncEveryN fsyncs on every SyncEveryNCount-th write: a power cut may lose the writes made
	// after the last one, fewer than SyncEveryNCount.
	SyncEveryN
	// SyncNever fsyncs only when a memtable is flushed, and on Open and Close: a power cut may lose
	// any write since then. A crash of the process alone loses nothing.
	SyncNever
)

// Options configures the DB.
type Options struct {
	MemtableBytes   int // a flush starts at this size, or when the log reaches four times it
	SyncMode        SyncPolicy
	SyncEveryNCount int
	BloomBitsPerKey int
	MaxOpenFiles    int
	FSRef           FileSystem
}

// DB is the LSM engine.
type DB struct {
	mu         sync.RWMutex
	dir        string
	opts       Options
	fs         FileSystem
	manifest   *Manifest
	mem        *MemTable
	imm        *MemTable
	wal        *WALWriter
	walBytes   int64 // length of the log
	l0Tables   []*SSTableReader
	l1Tables   []*SSTableReader
	tableFiles map[uint64]*SSTableReader
	writeOps   atomic.Int64
	closed     atomic.Bool
	lock       io.Closer
	failed     error // first storage failure; every later write returns it
}

// Open initializes or loads an LSM DB at dir. It returns ErrLocked while another DB, in this or
// another process, has dir open. It discards the incomplete record an interrupted write leaves at
// the end of the log, and removes tables that no manifest references. In a database written by an
// earlier version such tables may hold data, so they are renamed to *.sst.orphan and kept.
func Open(dir string, opts Options) (*DB, error) {
	if opts.MemtableBytes <= 0 {
		opts.MemtableBytes = DefaultMemtable
	}
	if opts.BloomBitsPerKey <= 0 {
		opts.BloomBitsPerKey = 10
	}
	if opts.FSRef == nil {
		opts.FSRef = DefaultFS
	}
	if opts.SyncEveryNCount <= 0 {
		opts.SyncEveryNCount = 100
	}

	db := &DB{
		dir:        dir,
		opts:       opts,
		fs:         opts.FSRef,
		mem:        NewMemTable(),
		tableFiles: make(map[uint64]*SSTableReader),
	}
	if err := db.fs.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if l, ok := db.fs.(Locker); ok {
		lock, err := l.Lock(db.path("LOCK"))
		if err != nil {
			return nil, err
		}
		db.lock = lock
	}
	if err := db.load(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func (db *DB) load() error {
	// A database without a manifest is new: make the directory itself durable first.
	switch _, err := db.fs.Stat(db.path("MANIFEST")); {
	case errors.Is(err, os.ErrNotExist):
		if err := db.syncAncestors(); err != nil {
			return err
		}
	case err != nil:
		return err
	}
	// A previous process may have died between a rename and its directory sync.
	if err := syncDir(db.fs, db.dir); err != nil {
		return err
	}

	manifest, err := OpenManifest(db.fs, db.dir)
	if err != nil {
		return err
	}
	db.manifest = manifest

	// Load SSTables recorded in Manifest
	levels := manifest.GetLevels()
	for _, id := range levels[0] {
		r, err := db.openTable(id)
		if err != nil {
			return err
		}
		db.l0Tables = append(db.l0Tables, r)
	}
	for _, id := range levels[1] {
		r, err := db.openTable(id)
		if err != nil {
			return err
		}
		db.l1Tables = append(db.l1Tables, r)
	}

	if err := db.recoverWAL(); err != nil {
		return err
	}
	if err := db.sweepUnreferenced(); err != nil {
		return err
	}
	return db.manifest.markWAL()
}

func (db *DB) path(name string) string {
	return db.dir + "/" + name
}

func (db *DB) tablePath(id uint64) string {
	return db.path(fmt.Sprintf("%06d.sst", id))
}

// syncAncestors syncs every directory above the database, any of which may just have been
// created. Above the parent, errors that no retry would change (no permission, or a filesystem that
// cannot sync directories) are ignored.
func (db *DB) syncAncestors() error {
	p := filepath.Dir(filepath.Clean(db.dir))
	if err := syncDir(db.fs, p); err != nil {
		return err
	}
	for filepath.Dir(p) != p {
		p = filepath.Dir(p)
		if err := syncDir(db.fs, p); err != nil && !errors.Is(err, os.ErrPermission) && !errors.Is(err, errors.ErrUnsupported) &&
			!errors.Is(err, syscall.EINVAL) {
			return err
		}
	}
	return nil
}

// recoverWAL replays the log and rewrites its valid prefix into a new file. That drops a torn
// tail before anything is appended after it, and puts on stable storage again whatever was read
// from the page cache, which a failed fsync may have left only there.
func (db *DB) recoverWAL() error {
	walPath := db.path("CURRENT.wal")
	data, err := ReadAll(db.fs, walPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if db.manifest.walCreated() {
			return newLSMError("corrupt_wal", "the write-ahead log is missing", nil)
		}
	case err != nil:
		return newLSMError("corrupt_wal", "unable to read wal", err)
	}
	entries, valid, err := parseWAL(data)
	if err != nil {
		return err
	}
	for _, e := range entries {
		db.apply(e.Type, e.Key, e.Value)
	}

	tmpPath := walPath + ".tmp"
	if err := writeFileSync(db.fs, tmpPath, data[:valid]); err != nil {
		return err
	}
	if err := db.fs.Rename(tmpPath, walPath); err != nil {
		return err
	}
	if err := syncDir(db.fs, db.dir); err != nil {
		return err
	}
	f, err := db.fs.OpenFile(walPath, os.O_RDWR|os.O_APPEND, 0o666)
	if err != nil {
		return err
	}
	db.wal = NewWALWriter(f)
	db.walBytes = int64(valid)
	return nil
}

// sweepUnreferenced deals with the files the manifest does not name, once everything it does name
// has been opened. Under a manifest of the current format they are what a crash or an interrupted
// compaction left behind, and are removed so they cannot pile up (best effort: a later Open
// retries). An earlier version could leave the only copy of some data in them, so under its
// manifest they are renamed aside and kept, as is a table whose ID was never handed out. That
// rename is made durable before anything rewrites the manifest.
func (db *DB) sweepUnreferenced() error {
	entries, err := db.fs.ReadDir(db.dir)
	if err != nil {
		return err
	}
	legacy, next := db.manifest.isLegacy(), db.manifest.nextFileID()
	moved := false
	for _, e := range entries {
		name := e.Name()
		if name == "MANIFEST.tmp" {
			_ = db.fs.Remove(db.path(name))
			continue
		}
		id, err := strconv.ParseUint(strings.TrimSuffix(name, ".sst"), 10, 64)
		if err != nil || name != fmt.Sprintf("%06d.sst", id) {
			continue
		}
		if _, used := db.tableFiles[id]; used {
			continue
		}
		if !legacy && id < next {
			_ = db.fs.Remove(db.tablePath(id))
			continue
		}
		if err := db.fs.Rename(db.tablePath(id), db.tablePath(id)+orphanSuffix); err != nil {
			return err
		}
		moved = true
	}
	if !moved {
		return nil
	}
	return syncDir(db.fs, db.dir)
}

func (db *DB) openTable(id uint64) (*SSTableReader, error) {
	f, err := db.fs.OpenFile(db.tablePath(id), os.O_RDONLY, 0)
	if err != nil {
		return nil, newLSMError("corrupt_sstable", "failed to open sstable file", err)
	}
	r, err := OpenSSTableReader(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	db.tableFiles[id] = r
	return r, nil
}

func (db *DB) validateBounds(k, v []byte) error {
	if len(k) > MaxKeyBytes {
		return ErrKeyTooLarge
	}
	if len(v) > MaxValueBytes {
		return ErrValTooLarge
	}
	return nil
}

// Put writes a key-value pair. An error other than a size limit or ErrClosed means the outcome is
// unknown and wraps ErrWriteFailed.
func (db *DB) Put(key, value []byte) error {
	if db.closed.Load() {
		return ErrClosed
	}
	if err := db.validateBounds(key, value); err != nil {
		return err
	}
	return db.commit([]BatchOperation{{Type: recordPut, Key: key, Value: value}})
}

// Delete marks a key as deleted. Errors are as for Put.
func (db *DB) Delete(key []byte) error {
	if db.closed.Load() {
		return ErrClosed
	}
	if err := db.validateBounds(key, nil); err != nil {
		return err
	}
	return db.commit([]BatchOperation{{Type: recordDelete, Key: key}})
}

// Write applies an atomic batch of operations: readers and crash recovery see all of them or none.
// Errors are as for Put.
func (db *DB) Write(b *Batch) error {
	if db.closed.Load() {
		return ErrClosed
	}
	if b == nil || len(b.ops) == 0 {
		return nil
	}
	for _, op := range b.ops {
		if err := db.validateBounds(op.Key, op.Value); err != nil {
			return err
		}
	}
	return db.commit(b.ops)
}

// commit logs the operations as one record, syncs as configured and only then applies them.
func (db *DB) commit(ops []BatchOperation) error {
	record, err := encodeBatch(ops)
	if err != nil {
		return err
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	if db.closed.Load() {
		return ErrClosed
	}
	if db.failed != nil {
		return db.failed
	}
	if err := db.wal.write(record); err != nil {
		return db.fail(err)
	}
	db.walBytes += int64(len(record))
	if err := db.applySyncPolicy(); err != nil {
		return db.fail(err)
	}
	for _, op := range ops {
		db.apply(op.Type, op.Key, op.Value)
	}
	if db.mem.Size() >= db.opts.MemtableBytes || db.walBytes/walFlushFactor >= int64(db.opts.MemtableBytes) {
		if err := db.freezeAndFlush(); err != nil {
			return db.fail(err)
		}
	}
	return nil
}

// fail stops all further writes. Retrying is not safe: after a failed fsync the kernel may have
// discarded the pages, and after a partial write the log ends in an incomplete record.
func (db *DB) fail(cause error) error {
	db.failed = newLSMError(ErrWriteFailed.Code, ErrWriteFailed.Message, cause)
	return db.failed
}

func (db *DB) apply(opType byte, key, value []byte) {
	if opType == recordDelete {
		db.mem.Delete(key)
		return
	}
	db.mem.Put(key, value)
}

func (db *DB) applySyncPolicy() error {
	switch db.opts.SyncMode {
	case SyncAlways:
		return db.wal.Sync()
	case SyncEveryN:
		if db.writeOps.Add(1)%int64(db.opts.SyncEveryNCount) == 0 {
			return db.wal.Sync()
		}
	case SyncNever:
		// no-op
	}
	return nil
}

// Get retrieves a key's value.
func (db *DB) Get(key []byte) ([]byte, error) {
	if db.closed.Load() {
		return nil, ErrClosed
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed.Load() {
		return nil, ErrClosed
	}

	// 1. Memtable
	if val, found, deleted := db.mem.Get(key); found {
		if deleted {
			return nil, ErrNotFound
		}
		return val, nil
	}

	// 2. Immutable memtable
	if db.imm != nil {
		if val, found, deleted := db.imm.Get(key); found {
			if deleted {
				return nil, ErrNotFound
			}
			return val, nil
		}
	}

	// 3. L0 SSTables (newest to oldest)
	for i := len(db.l0Tables) - 1; i >= 0; i-- {
		r := db.l0Tables[i]
		val, found, deleted, err := r.Get(key)
		if err != nil {
			return nil, err
		}
		if found {
			if deleted {
				return nil, ErrNotFound
			}
			return val, nil
		}
	}

	// 4. L1 SSTables
	for _, r := range db.l1Tables {
		val, found, deleted, err := r.Get(key)
		if err != nil {
			return nil, err
		}
		if found {
			if deleted {
				return nil, ErrNotFound
			}
			return val, nil
		}
	}

	return nil, ErrNotFound
}

// NewIterator creates a range iterator [lo, hi). It copies the matching entries when it is
// created, so later writes and compactions do not affect it.
func (db *DB) NewIterator(lo, hi []byte) (Iterator, error) {
	if db.closed.Load() {
		return nil, ErrClosed
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed.Load() {
		return nil, ErrClosed
	}

	// Youngest first: memtable, immutable memtable, L0 newest to oldest, L1.
	sources := [][]MemEntry{db.mem.All()}
	if db.imm != nil {
		sources = append(sources, db.imm.All())
	}
	tables, err := db.tableEntries()
	if err != nil {
		return nil, err
	}
	sources = append(sources, tables...)

	return &SliceIterator{
		entries: MergeSources(lo, hi, sources),
		hi:      append([]byte(nil), hi...),
	}, nil
}

// tableEntries reads every table, youngest first.
func (db *DB) tableEntries() ([][]MemEntry, error) {
	var sources [][]MemEntry
	for i := len(db.l0Tables) - 1; i >= 0; i-- {
		e, err := db.l0Tables[i].ReadAllEntries()
		if err != nil {
			return nil, err
		}
		sources = append(sources, e)
	}
	for _, r := range db.l1Tables {
		e, err := r.ReadAllEntries()
		if err != nil {
			return nil, err
		}
		sources = append(sources, e)
	}
	return sources, nil
}

// writeTable writes entries to a new table and makes both its contents and its name durable.
func (db *DB) writeTable(entries []MemEntry) (uint64, *SSTableReader, error) {
	id, err := db.manifest.AllocFileID()
	if err != nil {
		return 0, nil, err
	}
	f, err := db.fs.Create(db.tablePath(id))
	if err != nil {
		return 0, nil, err
	}
	w := NewSSTableWriter(f, db.opts.BloomBitsPerKey)
	for _, e := range entries {
		if err := w.Add(e.Key, e.Val, e.Deleted); err != nil {
			_ = f.Close()
			return 0, nil, err
		}
	}
	if err := w.Finish(); err != nil {
		_ = f.Close()
		return 0, nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return 0, nil, err
	}
	if err := f.Close(); err != nil {
		return 0, nil, err
	}
	if err := syncDir(db.fs, db.dir); err != nil {
		return 0, nil, err
	}
	r, err := db.openTable(id)
	if err != nil {
		return 0, nil, err
	}
	return id, r, nil
}

// freezeAndFlush flushes the active memtable to an L0 table and empties the log. The caller holds
// db.mu. On error the DB stops accepting writes, so db.imm stays readable and is never replaced,
// and the log keeps everything for the next Open.
func (db *DB) freezeAndFlush() error {
	// A log that survives the flush only in part would replay old values over the new table.
	if db.opts.SyncMode != SyncAlways {
		if err := db.wal.Sync(); err != nil {
			return err
		}
	}
	db.imm = db.mem
	db.mem = NewMemTable()

	id, r, err := db.writeTable(db.imm.All())
	if err != nil {
		return err
	}
	if err := db.manifest.AddSSTable(0, id); err != nil {
		return err
	}
	db.l0Tables = append(db.l0Tables, r)
	db.imm = nil

	if err := db.resetWAL(); err != nil {
		return err
	}

	// Trigger L0 -> L1 compaction if threshold reached (>= 4 tables in L0)
	if len(db.l0Tables) >= 4 {
		return db.compactL0ToL1()
	}
	return nil
}

// resetWAL empties the log. The truncation needs no sync of its own: the log was durable in full
// before the flush, so if the old contents come back they replay to the state of the table.
func (db *DB) resetWAL() error {
	_ = db.wal.Close()
	db.wal = nil
	f, err := db.fs.OpenFile(db.path("CURRENT.wal"), os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND, 0o666)
	if err != nil {
		return err
	}
	db.wal = NewWALWriter(f)
	db.walBytes = 0
	return nil
}

// compactL0ToL1 merges every table into one L1 table. The manifest moves from the old set to the
// new one in a single change; the old files are removed only after it is durable.
func (db *DB) compactL0ToL1() error {
	sources, err := db.tableEntries()
	if err != nil {
		return err
	}
	merged := MergeSources(nil, nil, sources)

	var ids []uint64
	var l1 []*SSTableReader
	if len(merged) > 0 {
		id, r, err := db.writeTable(merged)
		if err != nil {
			return err
		}
		ids, l1 = []uint64{id}, []*SSTableReader{r}
	}
	if err := db.manifest.ReplaceLevels(map[int][]uint64{0: nil, 1: ids}); err != nil {
		return err
	}
	db.l0Tables, db.l1Tables = nil, l1

	for id, r := range db.tableFiles {
		if len(ids) > 0 && id == ids[0] {
			continue
		}
		_ = r.DecRef()
		delete(db.tableFiles, id)
		_ = db.fs.Remove(db.tablePath(id)) // a file left behind is removed by the next Open
	}
	return nil
}

// Close syncs the log and releases the files and the lock. After a failed write it returns that
// failure, since it cannot vouch for what was not synced.
func (db *DB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed.Swap(true) {
		return nil
	}

	errs := []error{db.failed}
	if db.wal != nil {
		if db.failed == nil {
			errs = append(errs, db.wal.Sync())
		}
		errs = append(errs, db.wal.Close())
	}
	for _, r := range db.tableFiles {
		errs = append(errs, r.DecRef())
	}
	if db.lock != nil {
		errs = append(errs, db.lock.Close())
	}
	return errors.Join(errs...)
}
