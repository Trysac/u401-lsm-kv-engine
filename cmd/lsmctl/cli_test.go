package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Trysac/u401-lsm-kv-engine"
)

func newDB(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "db")
	t.Setenv("LSM_DIR", dir)
	if code := run([]string{"put", "key", "value"}); code != 0 {
		t.Fatalf("put = %d", code)
	}
	return dir
}

func TestReadsDoNotCreateADatabase(t *testing.T) {
	for _, args := range [][]string{{"get", "a"}, {"scan", "a", "z"}, {"check"}} {
		dir := filepath.Join(t.TempDir(), "typo")
		t.Setenv("LSM_DIR", dir)
		if code := run(args); code == 0 {
			t.Fatalf("%v of a missing database = 0", args)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%v created %s", args, dir)
		}
	}
}

func TestPutReportsAFailedWrite(t *testing.T) {
	newDB(t)
	if code := run([]string{"put", "big", strings.Repeat("v", lsmkvengine.MaxValueBytes+1)}); code != 1 {
		t.Fatalf("put of an oversized value = %d, want 1", code)
	}
}

type badClose struct{ lsmkvengine.DefaultOSFS }

type badCloseFile struct{ lsmkvengine.File }

func (f badCloseFile) Close() error {
	_ = f.File.Close()
	return errors.New("injected close error")
}

func (b badClose) OpenFile(name string, flag int, perm os.FileMode) (lsmkvengine.File, error) {
	f, err := b.DefaultOSFS.OpenFile(name, flag, perm)
	if err == nil && strings.HasSuffix(name, "CURRENT.wal") && flag&os.O_APPEND != 0 {
		return badCloseFile{f}, nil
	}
	return f, err
}

func TestCloseErrorsAreReported(t *testing.T) {
	newDB(t)
	old := fsys
	fsys = badClose{}
	defer func() { fsys = old }()
	for _, args := range [][]string{{"put", "a", "1"}, {"get", "key"}, {"scan", "a", "z"}, {"check"}} {
		if code := run(args); code != 1 {
			t.Fatalf("%v with a failing Close = %d, want 1", args, code)
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestOutputErrorsAreReported(t *testing.T) {
	newDB(t)
	old := stdout
	stdout = failWriter{}
	defer func() { stdout = old }()
	for _, args := range [][]string{{"put", "a", "1"}, {"get", "key"}, {"scan", "a", "z"}, {"check"}} {
		if code := run(args); code != 1 {
			t.Fatalf("%v with a failing output = %d, want 1", args, code)
		}
	}
}

func TestCheckReportsDamagedMetadata(t *testing.T) {
	damage := map[string]func(dir string) error{
		"empty manifest": func(dir string) error { return os.WriteFile(filepath.Join(dir, "MANIFEST"), nil, 0o600) },
		"flipped manifest bit": func(dir string) error {
			p := filepath.Join(dir, "MANIFEST")
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			data[len(data)/2] ^= 1
			return os.WriteFile(p, data, 0o600)
		},
		"flipped filter bit": func(dir string) error {
			p := filepath.Join(dir, "000001.sst")
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			data[len(data)-57] ^= 1 // last byte of the Bloom filter, before the 56-byte footer
			return os.WriteFile(p, data, 0o600)
		},
		"missing log": func(dir string) error { return os.Remove(filepath.Join(dir, "CURRENT.wal")) },
	}
	for name, harm := range damage {
		dir := newDB(t)
		db, err := lsmkvengine.Open(dir, lsmkvengine.Options{MemtableBytes: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(db.Put([]byte("k2"), []byte("v")), db.Close()); err != nil {
			t.Fatal(err)
		}
		if code := run([]string{"check"}); code != 0 {
			t.Fatalf("%s: check before the damage = %d", name, code)
		}
		if err := harm(dir); err != nil {
			t.Fatal(err)
		}
		if code := run([]string{"check"}); code != 1 {
			t.Fatalf("%s: check = %d, want 1", name, code)
		}
	}
}
