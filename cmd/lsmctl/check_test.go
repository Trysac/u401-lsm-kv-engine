package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Trysac/u401-lsm-kv-engine"
)

func TestCheckReadsEveryBlock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	t.Setenv("LSM_DIR", dir)
	db, err := lsmkvengine.Open(dir, lsmkvengine.Options{MemtableBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("key"), []byte(strings.Repeat("v", 100))); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	table := filepath.Join(dir, "000001.sst")
	data, err := os.ReadFile(table)
	if err != nil {
		t.Fatal(err)
	}
	data[20] ^= 0xFF // inside the data block, which Open does not read
	if err := os.WriteFile(table, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"check"}); code != 1 {
		t.Fatalf("check of a corrupt table = %d, want 1", code)
	}
}

func TestCheckDoesNotCreateADatabase(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "typo")
	t.Setenv("LSM_DIR", dir)
	if code := run([]string{"check"}); code != 1 {
		t.Fatalf("check of a missing database = %d, want 1", code)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("check created %s", dir)
	}
}
