package lsmkvengine_test

import (
	"fmt"
	"testing"

	"github.com/Trysac/u401-lsm-kv-engine"
)

func benchmarkPutDisk(b *testing.B, mode lsmkvengine.SyncPolicy) {
	db, err := lsmkvengine.Open(b.TempDir(), lsmkvengine.Options{SyncMode: mode})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	val := make([]byte, 100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := db.Put([]byte(fmt.Sprintf("key-%012d", i)), val); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPutDiskSyncAlways(b *testing.B) { benchmarkPutDisk(b, lsmkvengine.SyncAlways) }

func BenchmarkPutDiskSyncNever(b *testing.B) { benchmarkPutDisk(b, lsmkvengine.SyncNever) }
