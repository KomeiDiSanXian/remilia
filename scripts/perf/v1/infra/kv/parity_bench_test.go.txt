//go:build v1parity

package kv

import (
	"fmt"
	"path/filepath"
	"testing"
)

func BenchmarkParityStore(b *testing.B) {
	for _, n := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("Put/%d", n), func(b *testing.B) {
			db, err := Open(filepath.Join(b.TempDir(), "kv"))
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			for i := 0; i < n; i++ {
				key := fmt.Sprintf("key:%06d", i)
				if err := db.Set([]byte(key), []byte("value-0123456789")); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := db.Set([]byte("key:000000"), []byte("value-0123456789")); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("Get/%d", n), func(b *testing.B) {
			db, err := Open(filepath.Join(b.TempDir(), "kv"))
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			for i := 0; i < n; i++ {
				key := fmt.Sprintf("key:%06d", i)
				if err := db.Set([]byte(key), []byte("value-0123456789")); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := db.Get([]byte("key:000000")); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
