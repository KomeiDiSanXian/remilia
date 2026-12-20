// Command archlint 检查 v2 的架构/分层约束。
//
// 规则：
//   - 项目代码不得直接导入 encoding/json（统一使用 internal/jsonx）；
//   - 非 cmd/ 包不得导入 cmd/ 包；
//   - 基础抽象包不得导入具体后端/插件/应用装配；
//   - manifest-core 辅助包不得依赖 engine/fsm/scheduler/job/AI/state/lease/runtime；
//   - 顶层包组之间不得出现新的任意长度循环依赖（共享 internal/archlint 的
//     确定性 SCC 检测与包级边证据）；历史循环必须在显式 allowlist 中记录
//     owner、移除计划与跟踪 Issue，过期条目会让检查失败。
//
// 用法：go run ./tools/archlint [-root .] [-json]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
)

func main() {
	root := flag.String("root", ".", "repository/module root")
	jsonOut := flag.Bool("json", false, "print JSON report")
	flag.Parse()
	if flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "archlint: unexpected arguments:", flag.Args())
		os.Exit(2)
	}
	report, err := Run(context.Background(), *root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "archlint:", err)
		os.Exit(2)
	}
	if *jsonOut {
		raw, err := report.JSON()
		if err != nil {
			fmt.Fprintln(os.Stderr, "archlint: encode report:", err)
			os.Exit(2)
		}
		fmt.Println(string(raw))
	} else {
		for _, allowed := range report.Allowlisted {
			fmt.Fprintf(os.Stderr, "archlint: allowlisted cycle %s (owner=%s removal=%s): %s\n",
				allowed.Key, allowed.Owner, allowed.RemovalIssue, allowed.Plan)
		}
		for _, finding := range report.Findings {
			fmt.Fprintf(os.Stderr, "%s: [%s] %s\n", finding.Package, finding.Rule, finding.Message)
		}
		if len(report.Findings) == 0 {
			fmt.Fprintln(os.Stderr, "archlint: architecture rules passed")
		}
	}
	if len(report.Findings) > 0 {
		os.Exit(1)
	}
	if report.Errors > 0 {
		fmt.Fprintln(os.Stderr, errors.New("archlint: report contains errors"))
		os.Exit(1)
	}
}
