package lsmkvengine_test

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/Trysac/u401-lsm-kv-engine"
)

const writerDirEnv = "LSM_TEST_WRITER_DIR"

var processOpts = lsmkvengine.Options{MemtableBytes: 1024}

// TestWriterProcess is the child of TestKillProcess: it writes pairs forever and reports each
// one that was confirmed.
func TestWriterProcess(t *testing.T) {
	dir := os.Getenv(writerDirEnv)
	if dir == "" {
		t.Skip("helper process")
	}
	start, _ := strconv.Atoi(os.Getenv("LSM_TEST_WRITER_START"))
	db, err := lsmkvengine.Open(dir, processOpts)
	if err != nil {
		t.Fatal(err)
	}
	for i := start; ; i++ {
		b := lsmkvengine.NewBatch()
		b.Put([]byte(fmt.Sprintf("a%06d", i)), []byte(strconv.Itoa(i)))
		b.Put([]byte(fmt.Sprintf("b%06d", i)), []byte(strconv.Itoa(i)))
		if err := db.Write(b); err != nil {
			t.Fatal(err)
		}
		fmt.Printf("ack %d\n", i)
	}
}

// A real process with a real filesystem: it holds the lock while alive, and after kill -9 the lock
// is free and every confirmed batch is there, whole.
func TestKillProcess(t *testing.T) {
	dir := t.TempDir()
	next := 0
	for round := range 8 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWriterProcess$")
		cmd.Env = append(os.Environ(), writerDirEnv+"="+dir, "LSM_TEST_WRITER_START="+strconv.Itoa(next))
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(out)
		acked, want := -1, next+5+round*23
		for acked < want && lines.Scan() {
			if n, ok := strings.CutPrefix(lines.Text(), "ack "); ok {
				acked, _ = strconv.Atoi(n)
			}
		}
		_, lockErr := lsmkvengine.Open(dir, processOpts)
		_ = cmd.Process.Kill()
		for lines.Scan() {
			if n, ok := strings.CutPrefix(lines.Text(), "ack "); ok {
				if v, err := strconv.Atoi(n); err == nil {
					acked = v
				}
			}
		}
		_ = cmd.Wait()
		if acked < want {
			t.Fatalf("round %d: writer stopped at %d, want %d", round, acked, want)
		}
		if !errors.Is(lockErr, lsmkvengine.ErrLocked) {
			t.Fatalf("round %d: Open while another process holds the database: %v", round, lockErr)
		}

		db, err := lsmkvengine.Open(dir, processOpts)
		if err != nil {
			t.Fatalf("round %d: Open after kill: %v", round, err)
		}
		for i := 0; ; i++ {
			a, errA := db.Get([]byte(fmt.Sprintf("a%06d", i)))
			b, errB := db.Get([]byte(fmt.Sprintf("b%06d", i)))
			if errors.Is(errA, lsmkvengine.ErrNotFound) && errors.Is(errB, lsmkvengine.ErrNotFound) {
				if i <= acked {
					t.Fatalf("round %d: confirmed batch %d is missing", round, i)
				}
				next = i
				break
			}
			if errA != nil || errB != nil || string(a) != strconv.Itoa(i) || string(b) != strconv.Itoa(i) {
				t.Fatalf("round %d: batch %d is not whole: %q %v %q %v", round, i, a, errA, b, errB)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
