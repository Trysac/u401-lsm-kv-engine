package lsmkvengine_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Trysac/u401-lsm-kv-engine"
)

// snapshot returns the files of /db; restore builds a fresh MemFS holding them.
func snapshot(t *testing.T, fs lsmkvengine.FileSystem) map[string][]byte {
	t.Helper()
	entries, err := fs.ReadDir("/db")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, e := range entries {
		data, err := lsmkvengine.ReadAll(fs, "/db/"+e.Name())
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = data
	}
	return files
}

func restore(t *testing.T, files map[string][]byte) *lsmkvengine.MemFS {
	t.Helper()
	fs := lsmkvengine.NewMemFS()
	if err := fs.MkdirAll("/db", 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		writeFile(t, fs, "/db/"+name, data)
	}
	// The restored directory and its entries are on stable storage.
	for _, d := range []string{"/", "/db"} {
		if err := fs.SyncDir(d); err != nil {
			t.Fatal(err)
		}
	}
	return fs
}

func names(files map[string][]byte, suffix string) []string {
	var out []string
	for n := range files {
		if strings.HasSuffix(n, suffix) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// sample is a closed database with tables in L0 and L1 and records in the log.
func sample(t *testing.T) (map[string][]byte, map[string]string) {
	t.Helper()
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 200})
	want := map[string]string{}
	for i := 0; i < 27; i++ {
		k, v := fmt.Sprintf("k%02d", i%19), fmt.Sprintf("value-%02d-%s", i, strings.Repeat("y", 20))
		if err := db.Put([]byte(k), []byte(v)); err != nil {
			t.Fatal(err)
		}
		want[k] = v
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	files := snapshot(t, fs)
	if len(names(files, ".sst")) < 2 || len(files["CURRENT.wal"]) == 0 {
		t.Fatalf("sample too small: %v, wal %d", names(files, ".sst"), len(files["CURRENT.wal"]))
	}
	return files, want
}

// refused opens a damaged database: it must fail with want and leave every table alone.
func refused(t *testing.T, files map[string][]byte, want error, what string) {
	t.Helper()
	fs := restore(t, files)
	db, err := lsmkvengine.Open("/db", lsmkvengine.Options{FSRef: fs})
	if err == nil {
		_ = db.Close()
		t.Errorf("%s: Open succeeded", what)
	} else if !errors.Is(err, want) {
		t.Errorf("%s: Open = %v, want %v", what, err, want)
	}
	after := snapshot(t, fs)
	for _, n := range names(files, ".sst") {
		if !bytes.Equal(after[n], files[n]) {
			t.Errorf("%s: table %s was removed or changed", what, n)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

func with(files map[string][]byte, name string, data []byte) map[string][]byte {
	out := map[string][]byte{}
	for n, d := range files {
		out[n] = d
	}
	out[name] = data
	return out
}

func TestManifestEveryBitFlipIsCorruption(t *testing.T) {
	files, _ := sample(t)
	m := files["MANIFEST"]
	for i := range m {
		for bit := range 8 {
			bad := bytes.Clone(m)
			bad[i] ^= 1 << bit
			refused(t, with(files, "MANIFEST", bad), lsmkvengine.ErrCorruptManifest, fmt.Sprintf("byte %d bit %d of %q", i, bit, m))
		}
	}
	for n := range m {
		refused(t, with(files, "MANIFEST", m[:n]), lsmkvengine.ErrCorruptManifest, fmt.Sprintf("truncated to %d of %q", n, m))
	}
}

func TestEmptyManifest(t *testing.T) {
	files, _ := sample(t)
	refused(t, with(files, "MANIFEST", nil), lsmkvengine.ErrCorruptManifest, "empty manifest with tables and log")
	refused(t, map[string][]byte{"MANIFEST": nil, "CURRENT.wal": files["CURRENT.wal"]}, lsmkvengine.ErrCorruptManifest, "empty manifest with a log")
	refused(t, map[string][]byte{"MANIFEST": nil, "000001.sst.orphan": {1}}, lsmkvengine.ErrCorruptManifest, "empty manifest with a set-aside table")
	for _, f := range []map[string][]byte{{"MANIFEST": nil}, {"MANIFEST": nil, "CURRENT.wal": nil}} {
		db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: restore(t, f)})
		_ = db.Close()
	}
}

// A manifest without checksum, as earlier versions wrote it, is accepted only in their exact form.
func TestLegacyManifestIsValidatedStrictly(t *testing.T) {
	files, _ := sample(t)
	for _, bad := range []string{
		`{"next_file_id":99,"mevels":{"0":[1]}}`,
		`{"next_file_id":99,"Levels":{"0":[1]}}`,
		`{"next_file_id":99,"levels":{"2":[1]}}`,
		`{"next_file_id":1,"levels":{"0":[1]}}`,
		`{"next_file_id":99,"levels":{"0":[1,1]}}`,
		`{"next_file_id":99,"levels":{"0":[1],"1":[1]}}`,
		`{"next_file_id":99,"levels":{"0":[0]}}`,
		`{"next_file_id":99,"levels":{"1":[1,2]}}`,
		`{"next_file_id":0,"levels":null}`,
		`{"next_file_id":99}`,
		`{"next_file_id":99,"levels":{},"extra":1}`,
		`{"next_file_id":99,"levels":{},"wal_created":true}`,
		`{"next_file_id":99, "levels":{}}`,
		`{}`,
		`null`,
	} {
		refused(t, with(files, "MANIFEST", []byte(bad)), lsmkvengine.ErrCorruptManifest, bad)
	}
}

func TestUnknownManifestVersionIsRefused(t *testing.T) {
	files, _ := sample(t)
	bad := bytes.Replace(files["MANIFEST"], []byte("LSMMANIFEST2"), []byte("LSMMANIFEST3"), 1)
	if bytes.Equal(bad, files["MANIFEST"]) {
		t.Fatalf("manifest carries no format version: %q", bad)
	}
	refused(t, with(files, "MANIFEST", bad), lsmkvengine.ErrCorruptManifest, "newer version")
}

// legacyFiles is a database written by the version at da7cf31, with its unreferenced tables.
func legacyFiles(t *testing.T) (map[string][]byte, map[string]string) {
	t.Helper()
	files := map[string][]byte{}
	entries, err := os.ReadDir("testdata/legacy/db")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join("testdata/legacy/db", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = data
	}
	expected, err := os.ReadFile("testdata/legacy/expected.txt")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(expected)), "\n") {
		k, v, _ := strings.Cut(l, "=")
		want[k] = v
	}
	return files, want
}

func contents(t *testing.T, db *lsmkvengine.DB) map[string]string {
	t.Helper()
	it, err := db.NewIterator(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	got := map[string]string{}
	for ; it.Valid(); it.Next() {
		got[string(it.Key())] = string(it.Value())
	}
	return got
}

func wantContents(t *testing.T, db *lsmkvengine.DB, want map[string]string) {
	t.Helper()
	got := contents(t, db)
	if len(got) != len(want) {
		t.Fatalf("%d keys, want %d", len(got), len(want))
	}
	for k, v := range want {
		wantKey(t, db, k, v)
		if got[k] != v {
			t.Fatalf("scan of %s = %q, want %q", k, got[k], v)
		}
	}
}

func TestLegacyDatabaseKeepsUnreferencedTablesAndUpgrades(t *testing.T) {
	files, want := legacyFiles(t)
	var unreferenced []string
	for _, n := range names(files, ".sst") {
		var id uint64
		_, _ = fmt.Sscanf(n, "%d.sst", &id)
		m := string(files["MANIFEST"])
		list := "," + strings.NewReplacer("[", ",", "]", ",").Replace(m[strings.Index(m, "levels"):]) + ","
		if !strings.Contains(list, fmt.Sprintf(",%d,", id)) {
			unreferenced = append(unreferenced, n)
		}
	}
	if len(unreferenced) == 0 || files["MANIFEST"][0] != '{' {
		t.Fatalf("fixture has no unreferenced table or is not a legacy one: %q", files["MANIFEST"])
	}
	fs := restore(t, files)
	o := lsmkvengine.Options{FSRef: fs, MemtableBytes: 300}
	db := mustOpen(t, "/db", o)
	wantContents(t, db, want)
	_ = db.Close()
	after := snapshot(t, fs)
	for _, n := range unreferenced {
		if !bytes.Equal(after[n+".orphan"], files[n]) {
			t.Fatalf("unreferenced table %s was not kept", n)
		}
	}
	if after["MANIFEST"][0] != '{' {
		t.Fatalf("Open alone rewrote the legacy manifest: %q", after["MANIFEST"])
	}

	// The next write of the manifest uses the new format; the kept tables survive it and a power cut.
	db = mustOpen(t, "/db", o)
	for i := range 20 {
		k, v := fmt.Sprintf("n%02d", i), strings.Repeat("z", 40)
		if err := db.Put([]byte(k), []byte(v)); err != nil {
			t.Fatal(err)
		}
		want[k] = v
	}
	_ = db.Close()
	fs.Crash()
	db = mustOpen(t, "/db", o)
	wantContents(t, db, want)
	_ = db.Close()
	after = snapshot(t, fs)
	if !bytes.HasPrefix(after["MANIFEST"], []byte("LSMMANIFEST2 ")) {
		t.Fatalf("manifest was not upgraded: %q", after["MANIFEST"])
	}
	for _, n := range unreferenced {
		if !bytes.Equal(after[n+".orphan"], files[n]) {
			t.Fatalf("kept table %s was lost later", n)
		}
	}
}

// A database of the current format removes what a crash leaves behind, so nothing piles up.
func TestCrashLeftoversAreRemoved(t *testing.T) {
	files, _ := sample(t)
	// An ID already handed out and no longer referenced: what a failed removal leaves.
	if _, used := files["000001.sst"]; used {
		t.Fatal("table 1 should have been compacted away")
	}
	fs := restore(t, with(with(files, "000001.sst", []byte("left")), "MANIFEST.tmp", []byte("left")))
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	_ = db.Close()
	after := snapshot(t, fs)
	for _, n := range []string{"000001.sst", "000001.sst.orphan", "MANIFEST.tmp"} {
		if _, ok := after[n]; ok {
			t.Fatalf("%s is still there", n)
		}
	}
	// An ID never handed out cannot be a leftover: it is kept.
	fs = restore(t, with(files, "000900.sst", []byte("foreign")))
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	_ = db.Close()
	if string(snapshot(t, fs)["000900.sst.orphan"]) != "foreign" {
		t.Fatal("unknown table was not kept")
	}
}

func TestTableEveryBitFlipIsDetected(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 1 << 30})
	_ = db.Close()
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 300})
	want := map[string]string{}
	for i := range 6 {
		k, v := fmt.Sprintf("k%02d", i), strings.Repeat("v", 40)
		if err := db.Put([]byte(k), []byte(v)); err != nil {
			t.Fatal(err)
		}
		want[k] = v
	}
	_ = db.Close()
	files := snapshot(t, fs)
	tables := names(files, ".sst")
	if len(tables) == 0 {
		t.Fatal("no table")
	}
	name := tables[0]
	orig := files[name]
	for i := range orig {
		for bit := range 8 {
			bad := bytes.Clone(orig)
			bad[i] ^= 1 << bit
			db, err := lsmkvengine.Open("/db", lsmkvengine.Options{FSRef: restore(t, with(files, name, bad))})
			if err != nil {
				if !errors.Is(err, lsmkvengine.ErrCorruptSSTable) {
					t.Fatalf("byte %d bit %d: Open = %v", i, bit, err)
				}
				continue
			}
			for k, v := range want {
				got, err := db.Get([]byte(k))
				if err == nil && string(got) == v {
					continue
				}
				if !errors.Is(err, lsmkvengine.ErrCorruptSSTable) {
					t.Fatalf("byte %d of %d bit %d: Get(%s) = %q, %v without a corruption error", i, len(orig), bit, k, got, err)
				}
			}
			if it, err := db.NewIterator(nil, nil); err == nil {
				_ = it.Close()
				t.Fatalf("byte %d of %d bit %d: a full scan reported nothing", i, len(orig), bit)
			}
			_ = db.Close()
		}
	}
}

// Tables without checksums over index and filter, as earlier versions wrote them, are still
// bounds checked.
func TestLegacyTableWithDamagedIndexIsRefused(t *testing.T) {
	files, _ := legacyFiles(t)
	m := string(files["MANIFEST"])
	var id uint64
	if _, err := fmt.Sscanf(m[strings.Index(m, `"1":[`):], `"1":[%d`, &id); err != nil {
		if _, err := fmt.Sscanf(m[strings.Index(m, `"0":[`):], `"0":[%d`, &id); err != nil {
			t.Fatal(m)
		}
	}
	name := fmt.Sprintf("%06d.sst", id)
	bad := bytes.Clone(files[name])
	idx := int(bad[len(bad)-48]) | int(bad[len(bad)-47])<<8
	keyLen := int(bad[idx]) | int(bad[idx+1])<<8
	bad[idx+2+keyLen+8+7] = 0x7f // high byte of the block length
	refused(t, with(files, name, bad), lsmkvengine.ErrCorruptSSTable, "damaged legacy index")
}

func TestOverwritesDoNotGrowTheLog(t *testing.T) {
	for _, op := range []string{"put", "delete"} {
		fs := lsmkvengine.NewMemFS()
		const limit = 1000
		db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: limit})
		value := []byte(strings.Repeat("a", 100))
		var last string
		for i := range 500 {
			var err error
			if op == "put" {
				last = fmt.Sprintf("%03d%s", i, value)
				err = db.Put([]byte("counter"), []byte(last))
			} else {
				err = db.Delete([]byte("counter"))
			}
			if err != nil {
				t.Fatal(err)
			}
			info, err := fs.Stat("/db/CURRENT.wal")
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() > 4*limit {
				t.Fatalf("%s: log holds %d bytes after %d writes, memtable limit %d", op, info.Size(), i+1, limit)
			}
		}
		_ = db.Close()
		db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: limit})
		if op == "put" {
			wantKey(t, db, "counter", last)
		} else if _, err := db.Get([]byte("counter")); !errors.Is(err, lsmkvengine.ErrNotFound) {
			t.Fatal(err)
		}
		_ = db.Close()
	}
}

// The bound also holds for a log found at Open.
func TestLogSizeIsCountedAcrossOpens(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	o := lsmkvengine.Options{FSRef: fs, MemtableBytes: 1000}
	for i := range 100 {
		db := mustOpen(t, "/db", o)
		if err := db.Put([]byte("counter"), []byte(strings.Repeat("a", 100))); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		info, err := fs.Stat("/db/CURRENT.wal")
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > 4000 {
			t.Fatalf("log holds %d bytes after %d opens", info.Size(), i+1)
		}
	}
}

// shortWrites makes writes to matching files drop their last byte without an error.
type shortWrites struct {
	*lsmkvengine.MemFS
	match func(name string) bool
}

type shortFile struct{ lsmkvengine.File }

func (f shortFile) Write(p []byte) (int, error) { return f.File.Write(p[:len(p)-1]) }

func (s *shortWrites) OpenFile(name string, flag int, perm os.FileMode) (lsmkvengine.File, error) {
	f, err := s.MemFS.OpenFile(name, flag, perm)
	if err == nil && s.match != nil && flag&(os.O_WRONLY|os.O_RDWR) != 0 && s.match(name) {
		return shortFile{f}, nil
	}
	return f, err
}

func (s *shortWrites) Create(name string) (lsmkvengine.File, error) {
	return s.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func TestShortWriteWithoutErrorIsReported(t *testing.T) {
	for _, suffix := range []string{"MANIFEST.tmp", "CURRENT.wal.tmp"} {
		fs := &shortWrites{MemFS: lsmkvengine.NewMemFS()}
		db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
		_ = db.Put([]byte("a"), []byte("1"))
		_ = db.Close()
		if suffix == "MANIFEST.tmp" {
			fs = &shortWrites{MemFS: lsmkvengine.NewMemFS()}
		}
		fs.match = func(n string) bool { return strings.HasSuffix(n, suffix) }
		db, err := lsmkvengine.Open("/db", lsmkvengine.Options{FSRef: fs})
		if !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("%s: Open = %v, want short write", suffix, err)
		}
	}
	for _, suffix := range []string{"CURRENT.wal", ".sst"} {
		fs := &shortWrites{MemFS: lsmkvengine.NewMemFS()}
		o := lsmkvengine.Options{FSRef: fs, MemtableBytes: 100}
		if suffix == ".sst" {
			fs.match = func(n string) bool { return strings.HasSuffix(n, suffix) }
		}
		db := mustOpen(t, "/db", o)
		if suffix == "CURRENT.wal" {
			// The log handle is opened after the log is rewritten: reopen to wrap it.
			_ = db.Close()
			fs.match = func(n string) bool { return strings.HasSuffix(n, suffix) }
			db = mustOpen(t, "/db", o)
		}
		err := db.Put([]byte("a"), []byte(strings.Repeat("v", 200)))
		if !errors.Is(err, io.ErrShortWrite) || !errors.Is(err, lsmkvengine.ErrWriteFailed) {
			t.Fatalf("%s: Put = %v, want short write", suffix, err)
		}
		_ = db.Close()
	}
}

func TestMissingLogIsReported(t *testing.T) {
	fs := lsmkvengine.NewMemFS()
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	_ = db.Put([]byte("a"), []byte("1"))
	_ = db.Close()
	files := snapshot(t, fs)
	delete(files, "CURRENT.wal")
	refused(t, files, lsmkvengine.ErrCorruptWAL, "missing log")
}

func TestFailedSyncIsNotVisible(t *testing.T) {
	fs := &hookFS{MemFS: lsmkvengine.NewMemFS()}
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	if err := db.Put([]byte("a"), []byte("old")); err != nil {
		t.Fatal(err)
	}
	fs.sync = func(n string) error {
		if isWAL(n) {
			return errInjected
		}
		return nil
	}
	if err := db.Put([]byte("a"), []byte("new")); !errors.Is(err, errInjected) {
		t.Fatal(err)
	}
	wantKey(t, db, "a", "old")
	// Close cannot vouch for the failed write and says so.
	if err := db.Close(); !errors.Is(err, lsmkvengine.ErrWriteFailed) {
		t.Fatalf("Close after a failed write = %v", err)
	}
}

type recordFS struct {
	*lsmkvengine.MemFS
	ops []string
}

func (r *recordFS) OpenFile(name string, flag int, perm os.FileMode) (lsmkvengine.File, error) {
	r.ops = append(r.ops, "open "+filepath.ToSlash(name))
	return r.MemFS.OpenFile(name, flag, perm)
}

func (r *recordFS) SyncDir(name string) error {
	r.ops = append(r.ops, "syncdir "+filepath.ToSlash(name))
	return r.MemFS.SyncDir(name)
}

func (r *recordFS) Rename(a, b string) error {
	r.ops = append(r.ops, "rename "+filepath.ToSlash(b))
	return r.MemFS.Rename(a, b)
}

// A kept table must be durable under its new name before a manifest of the current format exists:
// under that manifest a table still named *.sst would be removed.
func TestKeptTablesAreSyncedBeforeTheManifestIsUpgraded(t *testing.T) {
	files, _ := legacyFiles(t)
	fs := &recordFS{MemFS: restore(t, files)}
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs, MemtableBytes: 1})
	defer db.Close()
	if err := db.Put([]byte("x"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	kept, synced := -1, false
	for i, op := range fs.ops {
		switch {
		case strings.HasSuffix(op, ".orphan"):
			kept = i
		case op == "syncdir /db" && kept >= 0:
			synced = true
		case op == "rename /db/MANIFEST":
			if kept < 0 || !synced {
				t.Fatalf("manifest upgraded before the kept tables were durable: %v", fs.ops[:i+1])
			}
			return
		}
	}
	t.Fatalf("no manifest write: %v", fs.ops)
}

// A previous process may have died between a rename and its directory sync: the directory is
// synced before anything in it is read.
func TestOpenSyncsTheDirectoryBeforeReadingIt(t *testing.T) {
	fs := &recordFS{MemFS: lsmkvengine.NewMemFS()}
	db := mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	_ = db.Close()
	fs.ops = nil
	db = mustOpen(t, "/db", lsmkvengine.Options{FSRef: fs})
	defer db.Close()
	synced, read := slices.Index(fs.ops, "syncdir /db"), slices.Index(fs.ops, "open /db/MANIFEST")
	if synced < 0 || read < 0 || synced > read {
		t.Fatalf("directory not synced before the manifest was read: %v", fs.ops)
	}
}
