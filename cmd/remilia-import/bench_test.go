package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func writeBenchLegacyLevelDB(b *testing.B, dir string, value any) {
	b.Helper()
	raw, err := jsonx.Marshal(value)
	if err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	db, err := leveldb.OpenFile(dir, nil)
	if err != nil {
		b.Fatal(err)
	}
	if err := db.Put([]byte(legacyStateKey), raw, nil); err != nil {
		_ = db.Close()
		b.Fatal(err)
	}
	if err := db.Close(); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkLegacyPlan 测量 v1 数据迁移规划（只读打开 LevelDB 快照并映射为
// v2 state 写入计划）：单个 goroutine，分别覆盖 64 个群欢迎配置与 64 条自定义
// 命令，测量读取/JSON 解码/校验与写入计划构造的开销，不包含真正写 v2 state。
func BenchmarkLegacyPlan(b *testing.B) {
	b.Run("Welcome/64groups", func(b *testing.B) {
		dir := filepath.Join(b.TempDir(), "welcome")
		configs := make(map[string]*legacyGroupConfig, 64)
		configs[legacyGlobalGroupID] = &legacyGroupConfig{
			WelcomeMessage: "global welcome {user}", WelcomeEnabled: true, WelcomeSet: true,
		}
		for i := range 64 {
			id := fmt.Sprintf("group-%03d", i)
			configs[id] = &legacyGroupConfig{
				WelcomeMessage:  "welcome {user} to " + id,
				WelcomeEnabled:  true,
				WelcomeSet:      true,
				FarewellMessage: "bye {user}",
				FarewellEnabled: true,
				FarewellSet:     true,
			}
		}
		writeBenchLegacyLevelDB(b, dir, configs)
		src := legacySource{path: dir, explicit: true}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			report, err := planWelcome(src)
			if err != nil {
				b.Fatal(err)
			}
			if report.Total != 65 || report.Mapped != 65 {
				b.Fatalf("report = %+v", report)
			}
		}
	})

	b.Run("CustomCommands/64rules", func(b *testing.B) {
		dir := filepath.Join(b.TempDir(), "customcommands")
		rules := make(map[string]legacyCommand, 64)
		for i := range 64 {
			name := fmt.Sprintf("cmd%03d", i)
			rules[name] = legacyCommand{
				Name:     name,
				Response: "response for " + name + " {user}",
				AuthorID: "42",
			}
		}
		writeBenchLegacyLevelDB(b, dir, rules)
		src := legacySource{path: dir, explicit: true}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			report, err := planCustomCommands(src)
			if err != nil {
				b.Fatal(err)
			}
			if report.Total != 64 || report.Mapped != 64 {
				b.Fatalf("report = %+v", report)
			}
		}
	})
}
