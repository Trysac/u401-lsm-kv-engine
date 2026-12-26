package lsmkvengine_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"testing"

	"github.com/Trysac/u401-lsm-kv-engine"
)

// legacyRecord is a WAL record as versions before ADR-0003 wrote it.
func legacyRecord(recType byte, key, val string) []byte {
	r := make([]byte, 11)
	binary.LittleEndian.PutUint16(r[4:6], uint16(len(key)))
	binary.LittleEndian.PutUint32(r[6:10], uint32(len(val)))
	r[10] = recType
	r = append(append(r, key...), val...)
	binary.LittleEndian.PutUint32(r[0:4], crc32.Checksum(r[4:], crc32.MakeTable(crc32.Castagnoli)))
	return r
}

func writeFile(t *testing.T, fs *lsmkvengine.MemFS, path string, data []byte) {
	t.Helper()
	if err := fs.MkdirAll("/db", 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := fs.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	_ = f.Sync()
	_ = f.Close()
}

func TestLegacyLogIsReadAndAppendedTo(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	old := bytes.Join([][]byte{
		legacyRecord(1, "a", "1"), legacyRecord(1, "b", "2"), legacyRecord(2, "a", ""),
		legacyRecord(1, "c", "3")[:9], // torn tail
	}, nil)
	writeFile(t, fs, "/db/CURRENT.wal", old)
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	if err := db.Put([]byte("d"), []byte("4")); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	defer db.Close()
	wantKey(t, db, "b", "2")
	wantKey(t, db, "d", "4")
	for _, k := range []string{"a", "c"} {
		if _, err := db.Get([]byte(k)); !errors.Is(err, lsmkvengine.ErrNotFound) {
			t.Fatalf("Get(%s) = %v, want not found", k, err)
		}
	}
}

func TestDamagedLogIsReportedNotTruncated(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	_ = db.Put([]byte("a"), []byte("1"))
	_ = db.Put([]byte("b"), []byte("2"))
	_ = db.Close()
	good, err := lsmkvengine.ReadAll(fs, "/db/CURRENT.wal")
	if err != nil {
		t.Fatal(err)
	}
	// Every single damaged byte of the first record, its length fields included.
	for i := range len(good) / 2 {
		bad := append([]byte(nil), good...)
		bad[i] ^= 0x40
		writeFile(t, fs, "/db/CURRENT.wal", bad)
		if db, err := lsmkvengine.Open("/db", lsmkvengine.Options{FSRef: fs}); !errors.Is(err, lsmkvengine.ErrCorruptWAL) {
			if err == nil {
				_ = db.Close()
			}
			t.Fatalf("byte %d damaged: Open = %v, want corrupt_wal", i, err)
		}
		if now, _ := lsmkvengine.ReadAll(fs, "/db/CURRENT.wal"); !bytes.Equal(now, bad) {
			t.Fatalf("byte %d damaged: the log was modified", i)
		}
	}
	// A tail of zeros is what a filesystem may leave after a power cut.
	writeFile(t, fs, "/db/CURRENT.wal", append(append([]byte(nil), good...), make([]byte, 64)...))
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	defer db.Close()
	wantKey(t, db, "b", "2")
}

func TestSizeLimitsDoNotDisableWrites(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 1 << 30})
	key := bytes.Repeat([]byte("k"), lsmkvengine.MaxKeyBytes)
	if err := db.Put(append(key, 'x'), nil); !errors.Is(err, lsmkvengine.ErrKeyTooLarge) {
		t.Fatalf("oversized key: %v", err)
	}
	b := lsmkvengine.NewBatch()
	value := make([]byte, lsmkvengine.MaxValueBytes)
	for i := range lsmkvengine.MaxBatchBytes/lsmkvengine.MaxValueBytes + 1 {
		b.Put([]byte{byte(i)}, value)
	}
	if err := db.Write(b); !errors.Is(err, lsmkvengine.ErrBatchTooLarge) {
		t.Fatalf("oversized batch: %v", err)
	}
	if err := db.Put(key, []byte("longest")); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	// Through the log, then through a table.
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 1})
	wantKey(t, db, string(key), "longest")
	_ = db.Put([]byte("z"), nil)
	_ = db.Close()
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	defer db.Close()
	wantKey(t, db, string(key), "longest")
}

func TestLostManifestKeepsTables(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 1})
	_ = db.Put([]byte("a"), []byte("1"))
	_ = db.Close()
	if err := fs.Remove("/db/MANIFEST"); err != nil {
		t.Fatal(err)
	}
	if _, err := lsmkvengine.Open("/db", lsmkvengine.Options{FSRef: fs}); !errors.Is(err, lsmkvengine.ErrCorruptManifest) {
		t.Fatalf("Open without manifest = %v, want corrupt_manifest", err)
	}
	if _, err := fs.Stat("/db/000001.sst"); errors.Is(err, os.ErrNotExist) {
		t.Fatal("table was removed")
	}
}
