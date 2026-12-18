package command

import "testing"

// BenchmarkParityParse 与 v1 command.ParseCommandLine 的同输入对照基准：
// 单个 goroutine，覆盖简单命令、位置参数、flag、引号与长参数 5 种输入，每次
// 迭代测量 command.Parse 的 token 化、flag/引号解析与分配（b.ReportAllocs）。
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
				if _, ok := Parse(c.in, "/"); !ok {
					b.Fatal("parse failed")
				}
			}
		})
	}
}
