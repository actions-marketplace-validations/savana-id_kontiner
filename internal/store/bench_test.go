package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// benchParallelPut writes from many goroutines into a store already holding
// a cluster's worth of state (4000 keys of 1 KiB, about 500 Boxes).
func benchParallelPut(b *testing.B, kv KV) {
	val := []byte(strings.Repeat("x", 1024))
	for i := range 4000 {
		kv.Put(fmt.Sprintf("seed/%d", i), val, -1)
	}
	var n atomic.Int64
	b.SetParallelism(16)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := kv.Put(fmt.Sprintf("k/%d", n.Add(1)), val, 0); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkPutFileKV(b *testing.B) {
	kv, err := OpenFileKV(filepath.Join(b.TempDir(), "state.json"))
	if err != nil {
		b.Fatal(err)
	}
	defer kv.Close()
	benchParallelPut(b, kv)
}

func BenchmarkPutEtcdKV(b *testing.B) {
	kv, err := OpenEtcd(EtcdOptions{Dir: filepath.Join(b.TempDir(), "etcd")})
	if err != nil {
		b.Fatal(err)
	}
	defer kv.Close()
	benchParallelPut(b, kv)
}
