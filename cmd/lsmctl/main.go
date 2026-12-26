package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Trysac/u401-lsm-kv-engine"
)

// Replaced by tests.
var (
	fsys   lsmkvengine.FileSystem = lsmkvengine.DefaultFS
	stdout io.Writer              = os.Stdout
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) < 1 {
		printUsage()
		return 2
	}

	dir := os.Getenv("LSM_DIR")
	if dir == "" {
		dir = ".lsm_data"
	}

	cmd := args[0]
	switch cmd {
	case "put":
		if len(args) < 3 {
			return 2
		}
		db, err := open(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error opening db: %v\n", err)
			return 2
		}
		if err := errors.Join(db.Put([]byte(args[1]), []byte(args[2])), db.Close()); err != nil {
			return failed(err)
		}
		return printLine("OK")

	case "get":
		if len(args) < 2 {
			return 2
		}
		db, err := openExisting(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error opening db: %v\n", err)
			return 2
		}
		val, err := db.Get([]byte(args[1]))
		if err := errors.Join(err, db.Close()); err != nil {
			fmt.Fprintf(os.Stderr, "not found or error: %v\n", err)
			return 1
		}
		return printLine(string(val))

	case "scan":
		if len(args) < 3 {
			return 2
		}
		db, err := openExisting(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error opening db: %v\n", err)
			return 2
		}
		if err := errors.Join(scan(db, args[1], args[2]), db.Close()); err != nil {
			return failed(err)
		}
		return 0

	case "stats":
		return printLine("stats: not implemented; use check to verify a database")

	case "check":
		if err := check(dir); err != nil {
			fmt.Fprintf(os.Stderr, "integrity error: %v\n", err)
			return 1
		}
		return printLine("integrity check: OK")

	default:
		printUsage()
		return 2
	}
}

func failed(err error) int {
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	return 1
}

func printLine(s string) int {
	if _, err := fmt.Fprintln(stdout, s); err != nil {
		return failed(err)
	}
	return 0
}

func open(dir string) (*lsmkvengine.DB, error) {
	return lsmkvengine.Open(dir, lsmkvengine.Options{FSRef: fsys})
}

// openExisting opens a database for a command that only reads: a mistyped path must not create one.
func openExisting(dir string) (*lsmkvengine.DB, error) {
	if _, err := fsys.Stat(filepath.Join(dir, "MANIFEST")); err != nil {
		return nil, err
	}
	return open(dir)
}

func scan(db *lsmkvengine.DB, lo, hi string) error {
	it, err := db.NewIterator([]byte(lo), []byte(hi))
	if err != nil {
		return err
	}
	for ; it.Valid(); it.Next() {
		if _, err := fmt.Fprintf(stdout, "%s: %s\n", it.Key(), it.Value()); err != nil {
			return errors.Join(err, it.Close())
		}
	}
	return it.Close()
}

// check opens an existing database, which replays its log, and reads every block of every table.
// Opening also repairs what a crash leaves behind: a torn log tail and unreferenced tables.
func check(dir string) error {
	db, err := openExisting(dir)
	if err != nil {
		return err
	}
	it, err := db.NewIterator(nil, nil)
	if err == nil {
		err = it.Close()
	}
	return errors.Join(err, db.Close())
}

func printUsage() {
	fmt.Println("Usage: lsmctl <command> [arguments]")
	fmt.Println("Commands:")
	fmt.Println("  put <key> <val>")
	fmt.Println("  get <key>")
	fmt.Println("  scan <lo> <hi>")
	fmt.Println("  stats")
	fmt.Println("  check")
}
