package lsmkvengine_test

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/Trysac/u401-lsm-kv-engine"
)

// faultFS counts every filesystem operation and breaks one of them: either that one alone, or
// (power cut) that one and everything after it.
type faultFS struct {
	mem      *lsmkvengine.MemFS
	rng      *rand.Rand
	ops      int
	failAt   int // 1-based; 0 never fails
	powerCut bool
	fired    bool
}

// step returns whether this operation must fail, and whether it is the first one to.
func (f *faultFS) step() (fail, first bool) {
	f.ops++
	if f.fired && f.powerCut {
		return true, false
	}
	if f.ops == f.failAt {
		f.fired = true
		return true, true
	}
	return false, false
}

// namespace runs a directory operation; the failing one may or may not have taken effect.
func (f *faultFS) namespace(op func() error) error {
	fail, first := f.step()
	if !fail {
		return op()
	}
	if first && f.rng.Intn(2) == 0 {
		_ = op()
	}
	return errInjected
}

func (f *faultFS) Create(name string) (lsmkvengine.File, error) {
	return f.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (f *faultFS) OpenFile(name string, flag int, perm os.FileMode) (lsmkvengine.File, error) {
	var file lsmkvengine.File
	err := f.namespace(func() (err error) {
		file, err = f.mem.OpenFile(name, flag, perm)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &faultFile{File: file, fs: f, name: name}, nil
}

func (f *faultFS) Remove(name string) error {
	return f.namespace(func() error { return f.mem.Remove(name) })
}

func (f *faultFS) Rename(a, b string) error {
	return f.namespace(func() error { return f.mem.Rename(a, b) })
}

func (f *faultFS) SyncDir(name string) error {
	if fail, _ := f.step(); fail {
		return errInjected
	}
	return f.mem.SyncDir(name)
}

func (f *faultFS) MkdirAll(path string, perm os.FileMode) error {
	return f.namespace(func() error { return f.mem.MkdirAll(path, perm) })
}

func (f *faultFS) ReadDir(name string) ([]os.DirEntry, error) {
	if fail, _ := f.step(); fail {
		return nil, errInjected
	}
	return f.mem.ReadDir(name)
}

func (f *faultFS) Stat(name string) (os.FileInfo, error) {
	if fail, _ := f.step(); fail {
		return nil, errInjected
	}
	return f.mem.Stat(name)
}

func (f *faultFS) Lock(name string) (io.Closer, error) {
	if fail, _ := f.step(); fail {
		return nil, errInjected
	}
	return f.mem.Lock(name)
}

type faultFile struct {
	lsmkvengine.File
	fs   *faultFS
	name string
}

func (h *faultFile) Read(p []byte) (int, error) {
	if fail, _ := h.fs.step(); fail {
		return 0, errInjected
	}
	return h.File.Read(p)
}

func (h *faultFile) ReadAt(p []byte, off int64) (int, error) {
	if fail, _ := h.fs.step(); fail {
		return 0, errInjected
	}
	return h.File.ReadAt(p, off)
}

func (h *faultFile) Stat() (os.FileInfo, error) {
	if fail, _ := h.fs.step(); fail {
		return nil, errInjected
	}
	return h.File.Stat()
}

func (h *faultFile) Write(p []byte) (int, error) {
	fail, first := h.fs.step()
	if !fail {
		return h.File.Write(p)
	}
	n := 0
	if first && len(p) > 0 {
		n, _ = h.File.Write(p[:h.fs.rng.Intn(len(p))])
	}
	return n, errInjected
}

func (h *faultFile) Sync() error {
	fail, first := h.fs.step()
	if !fail {
		return h.File.Sync()
	}
	if first && !h.fs.powerCut {
		h.fs.mem.FailSync(h.name)
	}
	return errInjected
}

type fault struct {
	at             int
	powerCut, torn bool
}

// sim runs one seeded sequence against a reference model.
type sim struct {
	t       *testing.T
	label   string
	rng     *rand.Rand
	fs      *faultFS
	db      *lsmkvengine.DB
	opts    lsmkvengine.Options
	history []map[string]string // state after each confirmed write
	floor   int                 // oldest entry of history a power cut may bring back
	pending map[string]string   // state if the write that failed did reach the log
	commits int                 // writes since Open, for SyncEveryN
	points  int                 // faults that fired
}

const simDir = "/data/db"

func newSim(t *testing.T, seed int64, label string) *sim {
	r := rand.New(rand.NewSource(seed))
	s := &sim{t: t, label: label, rng: r, history: []map[string]string{{}}}
	s.opts = lsmkvengine.Options{MemtableBytes: 80 + r.Intn(300)}
	switch r.Intn(5) {
	case 0:
		s.opts.SyncMode, s.opts.SyncEveryNCount = lsmkvengine.SyncEveryN, 1+r.Intn(5)
	case 1:
		s.opts.SyncMode = lsmkvengine.SyncNever
	}
	s.fs = &faultFS{mem: lsmkvengine.NewMemFS(), rng: r}
	s.opts.FSRef = s.fs
	return s
}

func (s *sim) fatalf(format string, args ...any) {
	s.t.Helper()
	s.t.Fatalf("%s mode=%d failAt=%d cut=%v: %s", s.label, s.opts.SyncMode, s.fs.failAt, s.fs.powerCut, fmt.Sprintf(format, args...))
}

func (s *sim) current() map[string]string { return s.history[len(s.history)-1] }

func (s *sim) arm(f fault) {
	s.fs.ops, s.fs.failAt, s.fs.powerCut, s.fs.fired = 0, f.at, f.powerCut, false
}

// open may fail only because of the injected fault, and then a retry must work.
func (s *sim) open() bool {
	db, err := lsmkvengine.Open(simDir, s.opts)
	if err != nil {
		if !s.fs.fired {
			s.fatalf("Open failed: %v", err)
		}
		if s.fs.powerCut {
			return false
		}
		if db, err = lsmkvengine.Open(simDir, s.opts); err != nil {
			s.fatalf("Open after a failed Open: %v", err)
		}
	}
	s.db, s.commits = db, 0
	return true
}

// read returns false if the injected fault hit the reads themselves.
func (s *sim) read() (map[string]string, bool) {
	before := s.fs.fired
	hit := func() bool { return s.fs.fired && (s.fs.powerCut || !before) }
	it, err := s.db.NewIterator(nil, nil)
	if err != nil {
		if hit() {
			return nil, false
		}
		s.fatalf("iterator: %v", err)
	}
	defer it.Close()
	got := map[string]string{}
	for ; it.Valid(); it.Next() {
		got[string(it.Key())] = string(it.Value())
	}
	for k := range 10 {
		key := fmt.Sprintf("k%d", k)
		v, err := s.db.Get([]byte(key))
		want, ok := got[key]
		if err != nil && hit() {
			return nil, false
		}
		if ok && (err != nil || string(v) != want) || !ok && !errors.Is(err, lsmkvengine.ErrNotFound) {
			s.fatalf("Get(%s) = %q, %v disagrees with the iterator (%q, %v)", key, v, err, want, ok)
		}
	}
	return got, true
}

func (s *sim) write() {
	next := maps.Clone(s.current())
	if s.pending != nil {
		next = maps.Clone(s.pending)
	}
	key := func() string { return fmt.Sprintf("k%d", s.rng.Intn(10)) }
	value := func() string { return strings.Repeat(string(rune('a'+s.rng.Intn(26))), s.rng.Intn(60)) }
	var err error
	switch s.rng.Intn(4) {
	case 0:
		k := key()
		delete(next, k)
		err = s.db.Delete([]byte(k))
	case 1:
		b := lsmkvengine.NewBatch()
		for range 2 + s.rng.Intn(4) {
			k := key()
			if s.rng.Intn(3) == 0 {
				delete(next, k)
				b.Delete([]byte(k))
			} else {
				next[k] = value()
				b.Put([]byte(k), []byte(next[k]))
			}
		}
		err = s.db.Write(b)
	default:
		k := key()
		next[k] = value()
		err = s.db.Put([]byte(k), []byte(next[k]))
	}
	switch {
	case err == nil:
		if s.pending != nil {
			s.fatalf("write accepted after a failed one")
		}
		s.history = append(s.history, next)
		s.commits++
		if s.opts.SyncMode == lsmkvengine.SyncAlways ||
			s.opts.SyncMode == lsmkvengine.SyncEveryN && s.commits%s.opts.SyncEveryNCount == 0 {
			s.floor = len(s.history) - 1
		}
	case !errors.Is(err, lsmkvengine.ErrWriteFailed) || !s.fs.fired:
		s.fatalf("unexpected write error: %v", err)
	case s.pending == nil:
		s.pending = next
	}
}

// verify checks what a reopened database holds and makes it the new reference.
func (s *sim) verify(powerLost bool) {
	got, _ := s.read()
	oldest := len(s.history) - 1
	if powerLost {
		oldest = s.floor
	}
	found := s.pending != nil && maps.Equal(got, s.pending)
	for i := len(s.history) - 1; i >= oldest && !found; i-- {
		found = maps.Equal(got, s.history[i])
	}
	if !found {
		s.fatalf("recovered %v\n confirmed %v\n pending %v (power lost %v)", got, s.current(), s.pending, powerLost)
	}
	s.history, s.floor, s.pending = []map[string]string{got}, 0, nil
}

// epoch runs writes with one armed fault, then stops the process (and maybe the power) and recovers.
func (s *sim) epoch(f fault, writes int) {
	s.label = fmt.Sprintf("%s fault{at %d cut %v torn %v}", strings.Split(s.label, " fault")[0], f.at, f.powerCut, f.torn)
	s.arm(f)
	if s.db == nil && !s.open() {
		s.restart(true, f.torn)
		return
	}
	after := 0
	for i := 0; i < writes && after < 3; i++ {
		if s.fs.fired {
			after++
			if s.fs.powerCut && after > 1 {
				break
			}
		}
		switch n := s.rng.Intn(20); {
		case n == 0:
			err := s.db.Close()
			s.db = nil
			if err != nil && !s.fs.fired {
				s.fatalf("close: %v", err)
			}
			if err == nil && s.pending == nil {
				s.floor = len(s.history) - 1 // Close synced the log
			}
			if !s.open() {
				s.restart(true, f.torn)
				return
			}
			if s.pending != nil && !(s.fs.powerCut && s.fs.fired) {
				s.verify(false) // the reopened database decides whether the failed write is there
			}
			if !s.fs.fired {
				s.floor = len(s.history) - 1 // so did Open
			}
		case n == 1 && !s.fs.fired:
			if got, ok := s.read(); ok && !maps.Equal(got, s.current()) {
				s.fatalf("live state %v, want %v", got, s.current())
			}
		default:
			s.write()
		}
	}
	powerLost := s.fs.powerCut && s.fs.fired || s.rng.Intn(2) == 0
	s.restart(powerLost, f.torn)
}

func (s *sim) restart(powerLost, torn bool) {
	if s.fs.fired {
		s.points++
	}
	if s.db != nil {
		if !powerLost {
			_ = s.db.Close()
		}
		s.db = nil
	}
	if powerLost {
		if torn {
			s.fs.mem.CrashTorn(s.rng)
		} else {
			s.fs.mem.Crash()
		}
	}
	s.arm(fault{})
	s.open()
	s.verify(powerLost)
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return def
}

// Every filesystem operation of each sequence fails once, in three ways: an isolated error, a
// power cut that keeps only synced state, and a torn power cut.
func TestFaultAtEveryOperation(t *testing.T) {
	seeds := envInt("LSM_FAULT_SEEDS", 6)
	if testing.Short() {
		seeds = 1
	}
	runs, points := 0, 0
	for seed := range seeds {
		label := fmt.Sprintf("seed=%d", seed)
		// The workload is the same for every k: the seeded generator is consumed identically
		// up to the fault.
		probe := newSim(t, int64(seed), label)
		probe.arm(fault{})
		if !probe.open() {
			t.Fatal("probe open")
		}
		for range 40 {
			probe.write()
		}
		total := probe.fs.ops
		for k := 1; k <= total; k++ {
			for _, f := range []fault{{at: k}, {at: k, powerCut: true}, {at: k, powerCut: true, torn: true}} {
				s := newSim(t, int64(seed), label)
				s.epoch(f, 40)
				s.epoch(fault{}, 8)
				runs++
				points += s.points
			}
		}
	}
	t.Logf("%d sequences, %d faults injected, %d seeds", runs, points, seeds)
}

// Random sequences with several faults each, including faults during recovery.
func TestRandomFaultSequences(t *testing.T) {
	runs := envInt("LSM_FAULT_RANDOM", 2000)
	if testing.Short() {
		runs = 100
	}
	points := 0
	for seed := range runs {
		s := newSim(t, int64(seed)+1_000_000, fmt.Sprintf("random seed=%d", seed))
		for range 4 {
			f := fault{at: 1 + s.rng.Intn(150), powerCut: s.rng.Intn(3) > 0, torn: s.rng.Intn(2) == 0}
			if s.rng.Intn(4) == 0 {
				f.at = 1 + s.rng.Intn(20) // during Open
			}
			s.epoch(f, 5+s.rng.Intn(30))
		}
		points += s.points
	}
	t.Logf("%d sequences, %d faults injected", runs, points)
}
