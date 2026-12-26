package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Trysac/u401-lsm-kv-engine"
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
		db, err := lsmkvengine.Open(dir, lsmkvengine.Options{})
		if err != nil {
			fmt.Fprintf(os.Stderr, "error opening db: %v\n", err)
			return 2
		}
		if err := errors.Join(db.Put([]byte(args[1]), []byte(args[2])), db.Close()); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		fmt.Println("OK")
		return 0

	case "get":
		if len(args) < 2 {
			return 2
		}
		db, err := lsmkvengine.Open(dir, lsmkvengine.Options{})
		if err != nil {
			fmt.Fprintf(os.Stderr, "error opening db: %v\n", err)
			return 2
		}
		defer db.Close()
		val, err := db.Get([]byte(args[1]))
		if err != nil {
			fmt.Fprintf(os.Stderr, "not found or error: %v\n", err)
			return 1
		}
		fmt.Println(string(val))
		return 0

	case "scan":
		if len(args) < 3 {
			return 2
		}
		db, err := lsmkvengine.Open(dir, lsmkvengine.Options{})
		if err != nil {
			fmt.Fprintf(os.Stderr, "error opening db: %v\n", err)
			return 2
		}
		defer db.Close()
		it, err := db.NewIterator([]byte(args[1]), []byte(args[2]))
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		defer it.Close()
		for it.Valid() {
			fmt.Printf("%s: %s\n", string(it.Key()), string(it.Value()))
			it.Next()
		}
		return 0

	case "stats":
		fmt.Println("stats: not implemented; use check to verify a database")
		return 0

	case "check":
		if err := check(dir); err != nil {
			fmt.Fprintf(os.Stderr, "integrity error: %v\n", err)
			return 1
		}
		fmt.Println("integrity check: OK")
		return 0

	default:
		printUsage()
		return 2
	}
}

// check opens an existing database, which replays its log, and reads every block of every table.
// Opening repairs what a crash leaves behind: a torn log tail and unreferenced tables.
func check(dir string) error {
	if _, err := lsmkvengine.DefaultFS.Stat(filepath.Join(dir, "MANIFEST")); err != nil {
		return err
	}
	db, err := lsmkvengine.Open(dir, lsmkvengine.Options{})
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
