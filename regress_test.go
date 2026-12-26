package lsmkvengine_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Trysac/u401-lsm-kv-engine"
)

var errInjected = errors.New("injected fault")

// hookFS lets a test fail individual operations of a MemFS.
type hookFS struct {
	*lsmkvengine.MemFS
	create      func(name string) error
	sync        func(name string) error
	write       func(name string, p []byte) (keep int, err error)
	afterRename func(newPath string)
}

type hookFile struct {
	lsmkvengine.File
	fs   *hookFS
	name string
}

func (h *hookFS) Create(name string) (lsmkvengine.File, error) {
	return h.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (h *hookFS) OpenFile(name string, flag int, perm os.FileMode) (lsmkvengine.File, error) {
	if h.create != nil && flag&os.O_CREATE != 0 {
		if err := h.create(name); err != nil {
			return nil, err
		}
	}
	f, err := h.MemFS.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &hookFile{File: f, fs: h, name: name}, nil
}

func (h *hookFS) Rename(a, b string) error {
	err := h.MemFS.Rename(a, b)
	if err == nil && h.afterRename != nil {
		h.afterRename(b)
	}
	return err
}

func (f *hookFile) Sync() error {
	if f.fs.sync != nil {
		if err := f.fs.sync(f.name); err != nil {
			return err
		}
	}
	return f.File.Sync()
}

func (f *hookFile) Write(p []byte) (int, error) {
	if f.fs.write != nil {
		if keep, err := f.fs.write(f.name, p); err != nil {
			n, _ := f.File.Write(p[:keep])
			return n, err
		}
	}
	return f.File.Write(p)
}

func mustOpen(t *testing.T, dir string, o lsmkvengine.Options) *lsmkvengine.DB {
	t.Helper()
	db, err := lsmkvengine.Open(dir, o)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return db
}

func wantKey(t *testing.T, db *lsmkvengine.DB, k, v string) {
	t.Helper()
	got, err := db.Get([]byte(k))
	if err != nil || string(got) != v {
		t.Fatalf("Get(%s) = %q, %v; want %q", k, got, err, v)
	}
}

func isWAL(name string) bool { return strings.HasSuffix(name, "CURRENT.wal") }

func TestRegressionSyncErrorIsReportedAndSticky(t *testing.T) {
	for _, op := range []string{"put", "delete", "batch"} {
		fs := &hookFS{MemFS: lsmkvengine.NewMemFS()}
		db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
		fail := true
		fs.sync = func(n string) error {
			if isWAL(n) && fail {
				fail = false
				return errInjected
			}
			return nil
		}
		var err error
		switch op {
		case "put":
			err = db.Put([]byte("a"), []byte("1"))
		case "delete":
			err = db.Delete([]byte("a"))
		case "batch":
			b := lsmkvengine.NewBatch()
			b.Put([]byte("a"), []byte("1"))
			err = db.Write(b)
		}
		if !errors.Is(err, errInjected) {
			t.Fatalf("%s after failed fsync returned %v", op, err)
		}
		if !errors.Is(err, lsmkvengine.ErrWriteFailed) {
			t.Fatalf("%s: want ErrWriteFailed, got %v", op, err)
		}
		if err := db.Put([]byte("b"), []byte("2")); !errors.Is(err, errInjected) || !errors.Is(err, lsmkvengine.ErrWriteFailed) {
			t.Fatalf("%s: write after failed fsync returned %v", op, err)
		}
		_ = db.Close()
	}
}

func TestRegressionPartialWALWrite(t *testing.T) {
	fs := &hookFS{MemFS: lsmkvengine.NewMemFS()}
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	if err := db.Put([]byte("a"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	fail := true
	fs.write = func(n string, p []byte) (int, error) {
		if isWAL(n) && fail {
			fail = false
			return len(p) / 2, errInjected
		}
		return 0, nil
	}
	if err := db.Put([]byte("b"), []byte("2")); err == nil {
		t.Fatal("partial write reported success")
	}
	_ = db.Put([]byte("c"), []byte("3"))
	_ = db.Close()
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	wantKey(t, db, "a", "1")
	_ = db.Close()
}

func appendRaw(t *testing.T, fs lsmkvengine.FileSystem, path string, edit func([]byte) []byte) {
	t.Helper()
	data, err := lsmkvengine.ReadAll(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fs.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write(edit(data))
	_ = f.Sync()
	_ = f.Close()
}

func TestRegressionTruncatedTailThenAppend(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	_ = db.Put([]byte("a"), []byte("1"))
	_ = db.Close()
	appendRaw(t, fs, "/db/CURRENT.wal", func(b []byte) []byte { return append(b, 0xDE, 0xAD, 0xBE, 0xEF, 1) })
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	if err := db.Put([]byte("b"), []byte("2")); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	wantKey(t, db, "a", "1")
	wantKey(t, db, "b", "2")
	_ = db.Close()
}

func TestRegressionBatchIsAtomicInRecovery(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	b := lsmkvengine.NewBatch()
	b.Put([]byte("a"), []byte("1"))
	b.Put([]byte("b"), []byte("2"))
	if err := db.Write(b); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	appendRaw(t, fs, "/db/CURRENT.wal", func(d []byte) []byte { return d[:len(d)-1] })
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	_, errA := db.Get([]byte("a"))
	_, errB := db.Get([]byte("b"))
	if (errA == nil) != (errB == nil) {
		t.Fatalf("half a batch recovered: a=%v b=%v", errA, errB)
	}
	_ = db.Close()
}

func TestRegressionFailedFlushLosesNothing(t *testing.T) {
	for _, stage := range []string{"create", "sstsync", "manifest"} {
		fs := &hookFS{MemFS: lsmkvengine.NewMemFS()}
		db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 100})
		failed := false
		trip := func(match bool) error {
			if match && !failed {
				failed = true
				return errInjected
			}
			return nil
		}
		switch stage {
		case "create":
			fs.create = func(n string) error { return trip(strings.HasSuffix(n, ".sst")) }
		case "sstsync":
			fs.sync = func(n string) error { return trip(strings.HasSuffix(n, ".sst")) }
		case "manifest":
			// Fail the manifest write that records the new table (the one listing it in L0).
			fs.write = func(n string, p []byte) (int, error) {
				return 0, trip(strings.HasSuffix(n, "MANIFEST.tmp") && bytes.Contains(p, []byte(`"0":[`)))
			}
		}
		acked := map[string]string{}
		for i := 0; i < 20; i++ {
			k, v := fmt.Sprintf("k%02d", i), strings.Repeat("v", 40)
			if db.Put([]byte(k), []byte(v)) == nil {
				acked[k] = v
			}
		}
		if !failed {
			t.Fatalf("%s: fault never fired", stage)
		}
		for k, v := range acked {
			wantKey(t, db, k, v)
		}
		_ = db.Close()
		db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
		for k, v := range acked {
			if got, err := db.Get([]byte(k)); err != nil || string(got) != v {
				t.Fatalf("%s: lost confirmed key %s: %v", stage, k, err)
			}
		}
		_ = db.Close()
	}
}

func TestRegressionCompactionManifestIsAtomic(t *testing.T) {
	fs := &hookFS{MemFS: lsmkvengine.NewMemFS()}
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 100})
	cut := false
	fs.afterRename = func(p string) {
		if !strings.HasSuffix(p, "MANIFEST") || cut {
			return
		}
		data, _ := lsmkvengine.ReadAll(fs.MemFS, p)
		var m lsmkvengine.ManifestState
		if err := json.Unmarshal(data[bytes.IndexByte(data, '\n')+1:], &m); err != nil {
			t.Fatal(err)
		}
		if m.NextFileID > 4 && len(m.Levels[0]) == 0 && len(m.Levels[1]) == 0 {
			cut = true
			fs.create = func(string) error { return errInjected }
			fs.write = func(string, []byte) (int, error) { return 0, errInjected }
			fs.sync = func(string) error { return errInjected }
		}
	}
	acked := map[string]string{}
	for i := 0; i < 20 && !cut; i++ {
		k, v := fmt.Sprintf("k%02d", i), strings.Repeat("v", 80)
		if db.Put([]byte(k), []byte(v)) == nil {
			acked[k] = v
		}
	}
	if cut {
		t.Fatalf("manifest went through a state with every table dropped (%d confirmed keys at risk)", len(acked))
	}
	_ = db.Close()
}

func TestRegressionConfirmedDataSurvivesLostDirectoryEntries(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/data/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 100})
	for i := 0; i < 7; i++ {
		if err := db.Put([]byte(fmt.Sprintf("k%d", i)), bytes.Repeat([]byte("v"), 40)); err != nil {
			t.Fatal(err)
		}
	}
	fs.Crash()
	db = mustOpen(t, "/data/db", lsmkvengine.Options{FSRef: fs})
	for i := 0; i < 7; i++ {
		wantKey(t, db, fmt.Sprintf("k%d", i), strings.Repeat("v", 40))
	}
	_ = db.Close()
}

func TestRegressionSecondOpenIsRefused(t *testing.T) {
	for name, o := range map[string]lsmkvengine.Options{"os": {}, "mem": {FSRef: lsmkvengine.NewMemFS()}} {
		dir := t.TempDir()
		db := mustOpen(t, dir, o)
		if second, err := lsmkvengine.Open(dir, o); !errors.Is(err, lsmkvengine.ErrLocked) {
			if err == nil {
				_ = second.Close()
			}
			t.Fatalf("%s: second Open = %v, want ErrLocked", name, err)
		}
		_ = db.Close()
		again := mustOpen(t, dir, o)
		_ = again.Close()
	}
}

func sstCount(t *testing.T, fs lsmkvengine.FileSystem, dir string) int {
	t.Helper()
	entries, err := fs.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sst") {
			n++
		}
	}
	return n
}

func TestRegressionObsoleteTablesAreRemoved(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 100})
	for i := 0; i < 60; i++ {
		_ = db.Put([]byte(fmt.Sprintf("k%02d", i)), bytes.Repeat([]byte("v"), 80))
	}
	if n := sstCount(t, fs, "/db"); n > 4 {
		t.Fatalf("%d sstables left after compaction, want at most 4", n)
	}
	_ = db.Close()
}

func TestRegressionMaxKeyMatchesFormat(t *testing.T) {
	if lsmkvengine.MaxKeyBytes != 65535 {
		t.Fatalf("MaxKeyBytes = %d, the format holds at most 65535", lsmkvengine.MaxKeyBytes)
	}
}

func TestRegressionCorruptIndexDoesNotPanic(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 10})
	_ = db.Put([]byte("a"), []byte("1"))
	_ = db.Close()
	// Index record of the only block: keylen(2) key(1) offset(8) length(8); corrupt the length.
	appendRaw(t, fs, "/db/000001.sst", func(d []byte) []byte {
		idx := int(d[len(d)-56]) | int(d[len(d)-55])<<8
		d[idx+2+1+8+7] = 0x7f
		return d
	})
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic on corrupt index: %v", r)
		}
	}()
	db, err := lsmkvengine.Open("/db", lsmkvengine.Options{FSRef: fs})
	if err != nil {
		return
	}
	defer db.Close()
	_, _ = db.Get([]byte("a"))
}
