// Package dice 提供骰子表达式（NdM+K）。
package dice

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/command"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// Plugin 是骰子插件。
type Plugin struct {
	maxDice  int
	maxSides int
}

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:  "v2",
			Name:        "dice",
			Version:     "2.0.0",
			Description: "骰子表达式（/r 2d6+3）",
			Scope:       plugin.ScopeAccount,
			Source:      plugin.SourceBuiltin,
			Isolation:   plugin.IsolationInProc,
		},
		Setup: setup,
	}
}

func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, fmt.Errorf("dice: engine is required")
	}
	p := &Plugin{maxDice: 100, maxSides: 1000}
	if raw, ok := pctx.Config["max_dice"].(int); ok && raw > 0 {
		p.maxDice = raw
	}
	if raw, ok := pctx.Config["max_sides"].(int); ok && raw > 0 {
		p.maxSides = raw
	}
	def := command.Definition{
		Name:     "r",
		Aliases:  []string{"roll", "dice"},
		Usage:    "/r <NdM+K>",
		Summary:  "掷骰子",
		Category: "娱乐",
	}
	handler := func(c *engine.Context) error {
		expr := strings.TrimSpace(strings.Join(c.Args(), " "))
		if expr == "" {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "用法：" + def.Usage})
		}
		total, detail, err := evaluate(expr, p.maxDice, p.maxSides, func(sides int) int {
			return rand.IntN(sides) + 1
		})
		if err != nil {
			return c.Reply(event.Segment{Type: event.SegmentText, Text: "表达式错误：" + err.Error()})
		}
		return c.Reply(event.Segment{Type: event.SegmentText, Text: fmt.Sprintf("🎲 %s = %d\n%s", expr, total, detail)})
	}
	for _, kind := range []event.Kind{event.KindGroupMessage, event.KindPrivateMessage} {
		pctx.Engine.OnDefinition(kind, def).ID("dice/" + string(kind)).Handle(handler)
	}
	return p, nil
}

type term struct {
	count int
	sides int
	add   int
}

func evaluate(expr string, maxDice, maxSides int, roll func(int) int) (int, string, error) {
	expr = strings.ReplaceAll(strings.ReplaceAll(expr, " ", ""), "D", "d")
	if expr == "" {
		return 0, "", fmt.Errorf("空表达式")
	}
	total := 0
	var parts []string
	sign := 1
	i := 0
	if expr[0] == '+' || expr[0] == '-' {
		if expr[0] == '-' {
			sign = -1
		}
		i++
	}
	for i < len(expr) {
		start := i
		for i < len(expr) && expr[i] != '+' && expr[i] != '-' {
			i++
		}
		raw := expr[start:i]
		if raw == "" {
			return 0, "", fmt.Errorf("表达式不完整")
		}
		t, err := parseTerm(raw)
		if err != nil {
			return 0, "", err
		}
		if t.count > maxDice {
			return 0, "", fmt.Errorf("骰子数量超过上限 %d", maxDice)
		}
		if t.sides > maxSides {
			return 0, "", fmt.Errorf("面数超过上限 %d", maxSides)
		}
		if t.sides > 0 {
			rolls := make([]string, 0, t.count)
			sum := 0
			for n := 0; n < t.count; n++ {
				v := roll(t.sides)
				sum += v
				rolls = append(rolls, strconv.Itoa(v))
			}
			subtotal := sum + t.add
			total += sign * subtotal
			parts = append(parts, fmt.Sprintf("%s%d%+d=[%s]", signStr(sign), subtotal, t.add, strings.Join(rolls, ",")))
		} else {
			total += sign * t.add
			parts = append(parts, fmt.Sprintf("%s%d", signStr(sign), t.add))
		}
		if i < len(expr) {
			if expr[i] == '-' {
				sign = -1
			} else {
				sign = 1
			}
			i++
		}
	}
	return total, strings.Join(parts, " "), nil
}

func parseTerm(raw string) (term, error) {
	var t term
	if idx := strings.IndexByte(raw, 'd'); idx >= 0 {
		countRaw := raw[:idx]
		sidesRaw := raw[idx+1:]
		t.count = 1
		if countRaw != "" {
			n, err := strconv.Atoi(countRaw)
			if err != nil || n <= 0 {
				return term{}, fmt.Errorf("骰子数量无效")
			}
			t.count = n
		}
		// 支持 2d6+3 在 term 内（+/- 已在顶层拆分，这里只处理纯 NdM）。
		n, err := strconv.Atoi(sidesRaw)
		if err != nil || n <= 0 {
			return term{}, fmt.Errorf("骰子面数无效")
		}
		t.sides = n
		return t, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return term{}, fmt.Errorf("无法解析 %q", raw)
	}
	t.add = n
	return t, nil
}

func signStr(sign int) string {
	if sign < 0 {
		return "-"
	}
	return "+"
}
