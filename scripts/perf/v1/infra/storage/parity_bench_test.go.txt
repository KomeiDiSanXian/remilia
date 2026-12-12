//go:build v1parity

package storage

import (
	"fmt"
	"testing"
)

type parityModel struct {
	ID    uint `gorm:"primaryKey"`
	Name  string
	Value string
}

func BenchmarkParitySQLite(b *testing.B) {
	p, err := NewMemory()
	if err != nil {
		b.Fatal(err)
	}
	if err := p.AutoMigrate(&parityModel{}); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if err := p.Create(&parityModel{Name: fmt.Sprintf("key:%06d", i), Value: "value-0123456789"}); err != nil {
			b.Fatal(err)
		}
	}
	b.Run("Create", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := p.Create(&parityModel{Name: "key:000000", Value: "value-0123456789"}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("First", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var m parityModel
			if err := p.Where("name = ?", "key:000000").First(&m); err != nil {
				b.Fatal(err)
			}
		}
	})
}
