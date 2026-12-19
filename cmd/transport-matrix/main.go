// Command transport-matrix 从 transport/conformance 生成适配器能力矩阵（#240）。
//
// 用法：
//
//	go run ./cmd/transport-matrix                  # 重新生成 docs/notes/44-capability-matrix.md
//	go run ./cmd/transport-matrix -check           # 只校验文件是否最新（CI 用）
//	go run ./cmd/transport-matrix -out -           # 输出到 stdout
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/transport"
	"github.com/KomeiDiSanXian/remilia/v2/transport/conformance"
)

const defaultOut = "docs/notes/44-capability-matrix.md"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run 是可测试的 CLI 入口，返回进程退出码。
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("transport-matrix", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", defaultOut, "输出文件；- 表示 stdout")
	check := fs.Bool("check", false, "只校验目标文件是否与生成结果一致")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	rows, err := conformance.Matrix()
	if err != nil {
		fmt.Fprintf(stderr, "transport-matrix: %v\n", err)
		return 1
	}
	generated := render(rows)

	if *check {
		current, err := os.ReadFile(*out)
		if err != nil {
			fmt.Fprintf(stderr, "transport-matrix: %v\n", err)
			return 1
		}
		if !bytes.Equal(current, generated) {
			fmt.Fprintf(stderr, "transport-matrix: %s 已过期，请运行 go run ./cmd/transport-matrix 后提交\n", *out)
			return 1
		}
		return 0
	}

	if *out == "-" {
		if _, err := stdout.Write(generated); err != nil {
			fmt.Fprintf(stderr, "transport-matrix: %v\n", err)
			return 1
		}
		return 0
	}
	if err := os.WriteFile(*out, generated, 0o644); err != nil {
		fmt.Fprintf(stderr, "transport-matrix: %v\n", err)
		return 1
	}
	return 0
}

func render(rows []conformance.Row) []byte {
	var b bytes.Buffer
	b.WriteString("<!-- 代码生成文件，请勿手工编辑。重新生成：go run ./cmd/transport-matrix -->\n")
	b.WriteString("# 适配器能力矩阵（生成，v2）\n\n")
	b.WriteString("> **状态：当前**（适用：framework v2.x / distribution remilia-v2.x；最后验证：2026-12-19）\n")
	b.WriteString(">\n")
	b.WriteString("> **本文件由 `cmd/transport-matrix` 从 `transport/conformance` 的适配器声明生成，不要手工编辑。**\n")
	b.WriteString("> 手工对照表见 [39-v1-platform-parity.md](39-v1-platform-parity.md)；本表只描述当前 v2 代码里\n")
	b.WriteString("> `Capabilities()` 的声明与 `Encode`/可选接口的实际能力。\n\n")
	b.WriteString("重新生成：\n\n")
	b.WriteString("```bash\n")
	b.WriteString("go run ./cmd/transport-matrix                     # 重写本文件\n")
	b.WriteString("go run ./cmd/transport-matrix -check              # 校验是否最新（CI 同款）\n")
	b.WriteString("go test -count=1 -race ./transport/conformance/... # 一致性套件\n")
	b.WriteString("```\n\n")
	b.WriteString("新增/修改适配器的步骤见 `transport/conformance/README.md`。\n\n")

	b.WriteString("## 动作与能力位\n\n")
	b.WriteString("| 适配器 | 模式 | 动作（ActionMask） | 能力位 | 文本上限 | 媒体上限 | 被动窗口 |\n")
	b.WriteString("|---|---|---|---|---|---|---|\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n",
			cell(row.Adapter), cell(row.Mode),
			orDash(strings.Join(row.Actions, ", ")),
			orDash(strings.Join(row.Flags, ", ")),
			textLimit(row.Caps.MaxTextBytes),
			mediaLimit(row.Caps.MaxMediaBytes),
			passive(row.Caps),
		)
	}

	b.WriteString("\n## 可选管理接口\n\n")
	b.WriteString("接口定义见 `transport/management.go` 与 `transport/media.go`；能力位为 true 时适配器\n")
	b.WriteString("必须实现对应接口（见一致性套件）。\n\n")
	b.WriteString("| 适配器 | 模式 | 已实现的接口 |\n")
	b.WriteString("|---|---|---|\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "| %s | %s | %s |\n",
			cell(row.Adapter), cell(row.Mode), orDash(strings.Join(row.Interfaces, ", ")))
	}

	b.WriteString("\n## 声明缺口与未验证项\n\n")
	b.WriteString("\"未声明但可编码\"是保守声明：`Encode` 能完成动作，但 `Capabilities()` 没有置位，\n")
	b.WriteString("命令门控会拒绝该动作。它被快照测试锁定，修正声明或据实记录都可以，但不能静默漂移。\n\n")
	b.WriteString("| 适配器 | 模式 | 未声明但可编码 | 未验证 | 备注 |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, row := range rows {
		var undeclared []string
		for _, u := range row.Undeclared {
			undeclared = append(undeclared, u.Action)
		}
		var unverified []string
		for _, u := range row.Unverified {
			unverified = append(unverified, u.Capability+": "+u.Reason)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n",
			cell(row.Adapter), cell(row.Mode),
			orDash(strings.Join(undeclared, ", ")),
			orDash(strings.Join(unverified, "<br>")),
			cell(row.Note),
		)
	}

	b.WriteString("\n## 一致性断言\n\n")
	b.WriteString("`go test ./transport/conformance/...` 对每一行执行以下检查：\n\n")
	b.WriteString("1. **动作**：`Capabilities().Actions` 声明的动作必须能被 `Encode` 完成；声明的动作不得返回\n")
	b.WriteString("   `transport.ErrNotSupported`；缺少 message_id/target/group/emoji 或空正文必须失败；\n")
	b.WriteString("   不支持动作与未知动作必须返回 typed `transport.ErrNotSupported`；未声明却可编码的动作与快照一致。\n")
	b.WriteString("2. **能力位 ↔ 路径**：`MediaUpload` 必须按平台把媒体 URL 编码到正确 JSON 字段/headers（群聊与频道\n")
	b.WriteString("   都验证，`MediaUploader` 是可选预上传接口）；`MultiMedia` 必须保留全部媒体（URL、本地文件与\n")
	b.WriteString("   文本/URL/本地混合场景），且能力位声明必须与本地多附件编码能力一致；\n")
	b.WriteString("   `Buttons`/`Embeds`/`Ephemeral`/`Markdown`/`ARK`/`Forward`/`Stream` 必须按平台解码出的结构化字段\n")
	b.WriteString("   校验（回调 ID、embed 字段、forward 节点、stream seq/final）；`GroupFiles`/`GroupFolders`/\n")
	b.WriteString("   `GuildRoles`/`ProxyFetch`/`MetaAPI`/`InternalAPI`/`OCR`/`Materials` 必须实现对应接口；\n")
	b.WriteString("   `MediaDownload` 必须实现 `transport.MediaDownloader`、通过 `MediaFixtures` 本地样本，未声明能力的\n")
	b.WriteString("   适配器调用必须返回 typed `ErrNotSupported`；\n")
	b.WriteString("   `Shardable` 与 `Shard()` 自洽且未连接不得报告 sharded；`ChannelReactions` 频道可编码、群聊返回 `ErrNotSupported`。\n")
	b.WriteString("3. **入站样本**：每个模式至少解码一条真实 wire 样本，字段级校验 Schema/Validate、OccurredAt、NativeID、\n")
	b.WriteString("   DedupKey、会话、发送者/角色、Mention 能力与每个消息段（文本/URL/Extra）。\n")
	b.WriteString("4. **typed unsupported**：平台明确不支持的管理调用必须能用 `errors.Is(err, transport.ErrNotSupported)`\n")
	b.WriteString("   识别；需要服务端返回 404/501 的路径由本地 mock server 提供。\n")
	b.WriteString("5. **被动窗口与限制**：声明被动窗口的适配器无 ticket 返回 `ErrReplyWindowExpired`（或明确主动推送）；\n")
	b.WriteString("   声明 `AckDeadline` 必须实现幂等 `InteractionAcker`；`MaxTextBytes`/`MaxMediaBytes` 边界可编码或显式拒绝。\n")
	b.WriteString("6. **模式差异**：WeChat ws/webhook、Discord gateway/interactions、OneBot reverse/forward/http_post、\n")
	b.WriteString("   Telegram polling/webhook 等全部模式分别验证，不能只测默认模式。\n\n")
	b.WriteString("生成的矩阵行数：")
	fmt.Fprintf(&b, "%d（平台：%s）。\n", len(rows), strings.Join(platforms(rows), ", "))
	b.WriteString("\n_生成时间不写入文件，保证 CI 可以逐字节比对。_\n")
	return b.Bytes()
}

func platforms(rows []conformance.Row) []string {
	seen := make(map[string]struct{}, len(rows))
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if _, ok := seen[row.Adapter]; ok {
			continue
		}
		seen[row.Adapter] = struct{}{}
		out = append(out, row.Adapter)
	}
	sort.Strings(out)
	return out
}

func cell(s string) string {
	if s == "" {
		return "—"
	}
	return strings.ReplaceAll(s, "|", `\|`)
}

func orDash(s string) string { return cell(s) }

func textLimit(n int) string {
	if n <= 0 {
		return "不限/未知"
	}
	return fmt.Sprintf("%d 字节", n)
}

func mediaLimit(n int64) string {
	if n <= 0 {
		return "—"
	}
	return humanBytes(n)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	suffix := []string{"KiB", "MiB", "GiB"}[exp]
	return fmt.Sprintf("%.0f %s", float64(n)/float64(div), suffix)
}

func passive(caps transport.Capabilities) string {
	parts := make([]string, 0, 2)
	if caps.Passive.MaxAge > 0 {
		parts = append(parts, formatDuration(caps.Passive.MaxAge))
	}
	if caps.Passive.MaxReplies > 0 {
		parts = append(parts, fmt.Sprintf("%d 条", caps.Passive.MaxReplies))
	}
	if len(parts) == 0 {
		return "—"
	}
	return strings.Join(parts, " / ")
}

func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "—"
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return d.String()
}
