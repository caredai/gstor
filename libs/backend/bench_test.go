package backend_test

import (
	"bytes"
	"fmt"
	"os"
	"testing"

	"github.com/caredai/gstor/libs/backend"
	"github.com/caredai/gstor/libs/core"
)

// BenchmarkFilePut measures durable writes to the file backend. Set
// GSTOR_BENCH_DIR to measure a particular file system.
func BenchmarkFilePut(b *testing.B) {
	dir := os.Getenv("GSTOR_BENCH_DIR")
	if dir == "" {
		dir = b.TempDir()
	} else {
		var err error
		if dir, err = os.MkdirTemp(dir, "bench"); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	f, err := backend.NewFile(dir, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	for _, size := range []int{1 << 10, 1 << 20} {
		data := bytes.Repeat([]byte{'x'}, size)
		b.Run(fmt.Sprintf("size=%dKiB", size>>10), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				i++
				l := loc(fmt.Sprintf("k%d", i%64), "v1")
				if _, err := f.Put(b.Context(), l, bytes.NewReader(data), core.PutOptions{ContentType: "text/plain", Size: int64(size)}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
