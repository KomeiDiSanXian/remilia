//go:build v1parity

package command

import "testing"

func BenchmarkParityParse(b *testing.B) {
	cases := []struct {
		name string
		in   string
	}{
		{"Simple", "/ping"},
		{"Args", "/weather Beijing Shanghai"},
		{"Flags", "/weather Beijing --unit=celsius --days=3 -v"},
		{"Quoted", `/say "hello world" --to=chat`},
		{"Long", "/cmd " + "abcdefghij " + "klmnopqrst " + "uvwxyz0123"},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := ParseCommandLine(c.in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
