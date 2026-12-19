package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// EvalLimits 是模板/表达式求值的统一限制。
type EvalLimits struct {
	MaxSteps       int
	MaxOutputBytes int
	Deadline       time.Time
	Now            func() time.Time
	Ctx            context.Context
}

func (l EvalLimits) normalize() EvalLimits {
	out := l
	if out.MaxSteps <= 0 {
		out.MaxSteps = DefaultLimits().MaxExpressionSteps
	}
	if out.MaxOutputBytes <= 0 {
		out.MaxOutputBytes = DefaultLimits().MaxOutputBytes
	}
	if out.Now == nil {
		out.Now = time.Now
	}
	return out
}

type evalState struct {
	limits EvalLimits
	steps  int
}

func (s *evalState) tick() error {
	if s.limits.Ctx != nil {
		if err := s.limits.Ctx.Err(); err != nil {
			return err
		}
	}
	s.steps++
	if s.steps > s.limits.MaxSteps {
		return fmt.Errorf("%w: expression step limit %d exceeded", ErrEvalLimit, s.limits.MaxSteps)
	}
	if !s.limits.Deadline.IsZero() && !s.limits.Now().Before(s.limits.Deadline) {
		return fmt.Errorf("%w: expression time limit exceeded", ErrEvalLimit)
	}
	return nil
}

// 求值相关错误。
var (
	// ErrEvalLimit 表示模板/表达式超过步数、时间或输出上限。
	ErrEvalLimit = errors.New("workflow: evaluation limit exceeded")
	// ErrEvalTemplate 表示模板语法/函数白名单错误。
	ErrEvalTemplate = errors.New("workflow: invalid template")
	// ErrEvalExpression 表示表达式语法/类型错误。
	ErrEvalExpression = errors.New("workflow: invalid expression")
)

func checkOutputBytes(s string, max int) (string, error) {
	if max > 0 && len(s) > max {
		return "", fmt.Errorf("%w: output size %d exceeds limit %d", ErrEvalLimit, len(s), max)
	}
	return s, nil
}

func evalFunction(name string, args []any) (any, error) {
	switch name {
	case "upper":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		return strings.ToUpper(s), nil
	case "lower":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		return strings.ToLower(s), nil
	case "trim":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		return strings.TrimSpace(s), nil
	case "trimPrefix":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		prefix, err := strArg(name, args, 1)
		if err != nil {
			return nil, err
		}
		return strings.TrimPrefix(s, prefix), nil
	case "trimSuffix":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		suffix, err := strArg(name, args, 1)
		if err != nil {
			return nil, err
		}
		return strings.TrimSuffix(s, suffix), nil
	case "replace":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		oldValue, err := strArg(name, args, 1)
		if err != nil {
			return nil, err
		}
		newValue, err := strArg(name, args, 2)
		if err != nil {
			return nil, err
		}
		if len(args) > 3 {
			n, err := intArg(name, args, 3)
			if err != nil {
				return nil, err
			}
			return strings.Replace(s, oldValue, newValue, n), nil
		}
		return strings.ReplaceAll(s, oldValue, newValue), nil
	case "split":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		sep, err := strArg(name, args, 1)
		if err != nil {
			return nil, err
		}
		return strings.Split(s, sep), nil
	case "join":
		list, err := sliceArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		sep, err := strArg(name, args, 1)
		if err != nil {
			return nil, err
		}
		parts := make([]string, 0, len(list))
		for _, item := range list {
			parts = append(parts, stringify(item))
		}
		return strings.Join(parts, sep), nil
	case "contains":
		haystack, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		needle, err := strArg(name, args, 1)
		if err != nil {
			return nil, err
		}
		return strings.Contains(haystack, needle), nil
	case "hasPrefix":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		prefix, err := strArg(name, args, 1)
		if err != nil {
			return nil, err
		}
		return strings.HasPrefix(s, prefix), nil
	case "hasSuffix":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		suffix, err := strArg(name, args, 1)
		if err != nil {
			return nil, err
		}
		return strings.HasSuffix(s, suffix), nil
	case "in":
		if len(args) != 2 {
			return nil, fmt.Errorf("%s expects 2 arguments", name)
		}
		switch container := args[0].(type) {
		case string:
			return strings.Contains(container, stringify(args[1])), nil
		case []string:
			needle := stringify(args[1])
			if slices.Contains(container, needle) {
				return true, nil
			}
			return false, nil
		case []any:
			needle := stringify(args[1])
			for _, item := range container {
				if stringify(item) == needle {
					return true, nil
				}
			}
			return false, nil
		default:
			return false, nil
		}
	case "len":
		if len(args) != 1 {
			return nil, fmt.Errorf("len expects 1 argument")
		}
		switch v := args[0].(type) {
		case string:
			return utf8.RuneCountInString(v), nil
		case []any:
			return len(v), nil
		case []string:
			return len(v), nil
		case map[string]any:
			return len(v), nil
		default:
			return 0, nil
		}
	case "default":
		if len(args) != 2 {
			return nil, fmt.Errorf("default expects 2 arguments")
		}
		if isTruthy(args[0]) {
			return args[0], nil
		}
		return args[1], nil
	case "coalesce":
		for _, arg := range args {
			if isTruthy(arg) {
				return arg, nil
			}
		}
		return "", nil
	case "add":
		return numericFold(args, func(a, b float64) float64 { return a + b })
	case "sub":
		return numericPair(args, func(a, b float64) float64 { return a - b })
	case "mul":
		return numericFold(args, func(a, b float64) float64 { return a * b })
	case "div":
		return numericPair(args, func(a, b float64) float64 {
			if b == 0 {
				return 0
			}
			return a / b
		})
	case "mod":
		return numericPair(args, func(a, b float64) float64 {
			if b == 0 {
				return 0
			}
			return math.Mod(a, b)
		})
	case "min":
		return numericFoldResult(args, true)
	case "max":
		return numericFoldResult(args, false)
	case "atoi":
		s, err := strArg(name, args, 0)
		if err != nil {
			return nil, err
		}
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return 0, nil
		}
		return n, nil
	case "string":
		if len(args) != 1 {
			return nil, fmt.Errorf("string expects 1 argument")
		}
		return stringify(args[0]), nil
	case "toJSON":
		if len(args) != 1 {
			return nil, fmt.Errorf("toJSON expects 1 argument")
		}
		raw, err := jsonx.Marshal(args[0])
		if err != nil {
			return "", err
		}
		return string(raw), nil
	case "sha256":
		if len(args) != 1 {
			return nil, fmt.Errorf("sha256 expects 1 argument")
		}
		sum := sha256.Sum256([]byte(stringify(args[0])))
		return hex.EncodeToString(sum[:]), nil
	default:
		return nil, fmt.Errorf("function %q is not allowed", name)
	}
}

func stringify(v any) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return value
	case bool:
		return strconv.FormatBool(value)
	case int:
		return strconv.Itoa(value)
	case int64:
		return strconv.FormatInt(value, 10)
	case uint64:
		return strconv.FormatUint(value, 10)
	case float64:
		if math.Trunc(value) == value && math.Abs(value) < 1e15 {
			return strconv.FormatInt(int64(value), 10)
		}
		return strconv.FormatFloat(value, 'f', -1, 64)
	default:
		raw, err := jsonx.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(raw)
	}
}

func toNumber(v any) (float64, bool) {
	switch value := v.(type) {
	case int:
		return float64(value), true
	case int64:
		return float64(value), true
	case uint64:
		return float64(value), true
	case float64:
		return value, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	case bool:
		if value {
			return 1, true
		}
		return 0, true
	default:
		return 0, false
	}
}

func isTruthy(v any) bool {
	switch value := v.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return value != ""
	case int:
		return value != 0
	case int64:
		return value != 0
	case uint64:
		return value != 0
	case float64:
		return value != 0
	case []any:
		return len(value) > 0
	case []string:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	default:
		return true
	}
}

func strArg(name string, args []any, idx int) (string, error) {
	if idx >= len(args) {
		return "", fmt.Errorf("%s missing argument %d", name, idx+1)
	}
	return stringify(args[idx]), nil
}

func intArg(name string, args []any, idx int) (int, error) {
	if idx >= len(args) {
		return 0, fmt.Errorf("%s missing argument %d", name, idx+1)
	}
	f, ok := toNumber(args[idx])
	if !ok {
		return 0, fmt.Errorf("%s argument %d is not a number", name, idx+1)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < float64(math.MinInt) || f > float64(math.MaxInt) {
		return 0, fmt.Errorf("%s argument %d is out of integer range", name, idx+1)
	}
	return int(f), nil
}

func sliceArg(name string, args []any, idx int) ([]any, error) {
	if idx >= len(args) {
		return nil, fmt.Errorf("%s missing argument %d", name, idx+1)
	}
	switch v := args[idx].(type) {
	case []any:
		return v, nil
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s argument %d is not a list", name, idx+1)
	}
}

func numericFold(args []any, op func(a, b float64) float64) (any, error) {
	if len(args) == 0 {
		return 0, nil
	}
	acc, ok := toNumber(args[0])
	if !ok {
		return nil, fmt.Errorf("argument is not a number")
	}
	for _, arg := range args[1:] {
		n, ok := toNumber(arg)
		if !ok {
			return nil, fmt.Errorf("argument is not a number")
		}
		acc = op(acc, n)
	}
	return normalizeNumber(acc), nil
}

func numericPair(args []any, op func(a, b float64) float64) (any, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("expected 2 numeric arguments")
	}
	a, ok := toNumber(args[0])
	if !ok {
		return nil, fmt.Errorf("argument 1 is not a number")
	}
	b, ok := toNumber(args[1])
	if !ok {
		return nil, fmt.Errorf("argument 2 is not a number")
	}
	return normalizeNumber(op(a, b)), nil
}

func numericFoldResult(args []any, wantMin bool) (any, error) {
	if len(args) == 0 {
		return 0, nil
	}
	acc, ok := toNumber(args[0])
	if !ok {
		return nil, fmt.Errorf("argument is not a number")
	}
	for _, arg := range args[1:] {
		n, ok := toNumber(arg)
		if !ok {
			return nil, fmt.Errorf("argument is not a number")
		}
		if (wantMin && n < acc) || (!wantMin && n > acc) {
			acc = n
		}
	}
	return normalizeNumber(acc), nil
}

func normalizeNumber(v float64) any {
	if math.Trunc(v) == v && math.Abs(v) < 1e15 {
		return int64(v)
	}
	return v
}

// templateFuncs 是模板与表达式共用的白名单函数集合。
func templateFuncs() map[string]any {
	names := []string{
		"upper", "lower", "trim", "trimPrefix", "trimSuffix", "replace",
		"split", "join", "contains", "hasPrefix", "hasSuffix", "in",
		"len", "default", "coalesce", "add", "sub", "mul", "div", "mod",
		"min", "max", "atoi", "string", "toJSON", "sha256",
	}
	out := make(map[string]any, len(names))
	for _, name := range names {
		n := name
		out[n] = func(args ...any) (any, error) {
			return evalFunction(n, args)
		}
	}
	return out
}

func isAllowedFunction(name string) bool {
	switch name {
	case "upper", "lower", "trim", "trimPrefix", "trimSuffix", "replace",
		"split", "join", "contains", "hasPrefix", "hasSuffix", "in",
		"len", "default", "coalesce", "add", "sub", "mul", "div", "mod",
		"min", "max", "atoi", "string", "toJSON", "sha256":
		return true
	default:
		return false
	}
}

// ---- 表达式解析/求值 ----

type exprTokenKind int

const (
	tokEOF exprTokenKind = iota
	tokNumber
	tokString
	tokIdent
	tokPath
	tokOp
	tokLParen
	tokRParen
	tokComma
)

type exprToken struct {
	kind exprTokenKind
	text string
	num  float64
}

type exprNode interface {
	eval(*evalState, map[string]any) (any, error)
}

type exprParser struct {
	tokens []exprToken
	pos    int
}

func parseExpression(src string) (exprNode, error) {
	tokens, err := lexExpression(src)
	if err != nil {
		return nil, err
	}
	p := &exprParser{tokens: tokens}
	node, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokEOF {
		return nil, fmt.Errorf("%w: unexpected token %q", ErrEvalExpression, p.peek().text)
	}
	return node, nil
}

func lexExpression(src string) ([]exprToken, error) {
	var out []exprToken
	for i := 0; i < len(src); {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		switch c {
		case '(':
			out = append(out, exprToken{kind: tokLParen, text: "("})
			i++
			continue
		case ')':
			out = append(out, exprToken{kind: tokRParen, text: ")"})
			i++
			continue
		case ',':
			out = append(out, exprToken{kind: tokComma, text: ","})
			i++
			continue
		case '"', '\'':
			quote := c
			i++
			var b strings.Builder
			closed := false
			for i < len(src) {
				ch := src[i]
				if ch == '\\' && i+1 < len(src) {
					i++
					switch src[i] {
					case 'n':
						b.WriteByte('\n')
					case 't':
						b.WriteByte('\t')
					case 'r':
						b.WriteByte('\r')
					default:
						b.WriteByte(src[i])
					}
					i++
					continue
				}
				if ch == quote {
					closed = true
					i++
					break
				}
				b.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, fmt.Errorf("%w: unterminated string", ErrEvalExpression)
			}
			out = append(out, exprToken{kind: tokString, text: b.String()})
			continue
		}
		if c >= '0' && c <= '9' {
			start := i
			for i < len(src) && ((src[i] >= '0' && src[i] <= '9') || src[i] == '.') {
				i++
			}
			num, err := strconv.ParseFloat(src[start:i], 64)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid number %q", ErrEvalExpression, src[start:i])
			}
			out = append(out, exprToken{kind: tokNumber, text: src[start:i], num: num})
			continue
		}
		if c == '.' {
			start := i
			i++
			for {
				segStart := i
				for i < len(src) && isIdentByte(src[i]) {
					i++
				}
				if i == segStart {
					return nil, fmt.Errorf("%w: empty path segment", ErrEvalExpression)
				}
				if i < len(src) && src[i] == '.' && i+1 < len(src) && isIdentStart(src[i+1]) {
					i++
					continue
				}
				break
			}
			out = append(out, exprToken{kind: tokPath, text: src[start:i]})
			continue
		}
		if isIdentStart(c) {
			start := i
			for i < len(src) && isIdentByte(src[i]) {
				i++
			}
			ident := src[start:i]
			switch ident {
			case "and", "or", "not", "in":
				out = append(out, exprToken{kind: tokOp, text: ident})
			default:
				out = append(out, exprToken{kind: tokIdent, text: ident})
			}
			continue
		}
		if strings.ContainsRune("=!<>+-*/%&|", rune(c)) {
			start := i
			i++
			if i < len(src) {
				next := src[i]
				if (c == '=' && next == '=') || (c == '!' && next == '=') ||
					(c == '<' && next == '=') || (c == '>' && next == '=') ||
					(c == '&' && next == '&') || (c == '|' && next == '|') {
					i++
				}
			}
			out = append(out, exprToken{kind: tokOp, text: src[start:i]})
			continue
		}
		return nil, fmt.Errorf("%w: unexpected character %q", ErrEvalExpression, string(c))
	}
	out = append(out, exprToken{kind: tokEOF})
	return out, nil
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentByte(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9') || c == '-'
}

func (p *exprParser) peek() exprToken {
	if p.pos >= len(p.tokens) {
		return exprToken{kind: tokEOF}
	}
	return p.tokens[p.pos]
}

func (p *exprParser) next() exprToken {
	t := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return t
}

func (p *exprParser) parseOr() (exprNode, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokOp && (p.peek().text == "or" || p.peek().text == "||") {
		p.next()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &exprBinary{op: "or", left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseAnd() (exprNode, error) {
	left, err := p.parseCompare()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokOp && (p.peek().text == "and" || p.peek().text == "&&") {
		p.next()
		right, err := p.parseCompare()
		if err != nil {
			return nil, err
		}
		left = &exprBinary{op: "and", left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseCompare() (exprNode, error) {
	left, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokOp {
		op := p.peek().text
		switch op {
		case "==", "!=", "<", "<=", ">", ">=", "in":
			p.next()
			right, err := p.parseAdd()
			if err != nil {
				return nil, err
			}
			left = &exprBinary{op: op, left: left, right: right}
		default:
			return left, nil
		}
	}
	return left, nil
}

func (p *exprParser) parseAdd() (exprNode, error) {
	left, err := p.parseMul()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokOp && (p.peek().text == "+" || p.peek().text == "-") {
		op := p.next().text
		right, err := p.parseMul()
		if err != nil {
			return nil, err
		}
		left = &exprBinary{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseMul() (exprNode, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokOp && (p.peek().text == "*" || p.peek().text == "/" || p.peek().text == "%") {
		op := p.next().text
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = &exprBinary{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseUnary() (exprNode, error) {
	if p.peek().kind == tokOp && (p.peek().text == "not" || p.peek().text == "!" || p.peek().text == "-") {
		op := p.next().text
		child, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &exprUnary{op: op, child: child}, nil
	}
	return p.parsePrimary()
}

func (p *exprParser) parsePrimary() (exprNode, error) {
	t := p.next()
	switch t.kind {
	case tokNumber:
		return &exprLiteral{value: t.num}, nil
	case tokString:
		return &exprLiteral{value: t.text}, nil
	case tokPath:
		return &exprPath{path: strings.Split(strings.TrimPrefix(t.text, "."), ".")}, nil
	case tokIdent:
		switch t.text {
		case "true":
			return &exprLiteral{value: true}, nil
		case "false":
			return &exprLiteral{value: false}, nil
		case "null", "nil":
			return &exprLiteral{value: nil}, nil
		}
		if !isAllowedFunction(t.text) {
			return nil, fmt.Errorf("%w: function %q is not allowed", ErrEvalExpression, t.text)
		}
		if p.peek().kind != tokLParen {
			return nil, fmt.Errorf("%w: function %q requires parentheses", ErrEvalExpression, t.text)
		}
		p.next()
		var args []exprNode
		if p.peek().kind != tokRParen {
			for {
				arg, err := p.parseOr()
				if err != nil {
					return nil, err
				}
				args = append(args, arg)
				if p.peek().kind == tokComma {
					p.next()
					continue
				}
				break
			}
		}
		if p.peek().kind != tokRParen {
			return nil, fmt.Errorf("%w: missing closing parenthesis", ErrEvalExpression)
		}
		p.next()
		return &exprCall{name: t.text, args: args}, nil
	case tokLParen:
		inner, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.peek().kind != tokRParen {
			return nil, fmt.Errorf("%w: missing closing parenthesis", ErrEvalExpression)
		}
		p.next()
		return inner, nil
	default:
		return nil, fmt.Errorf("%w: unexpected token %q", ErrEvalExpression, t.text)
	}
}

type exprLiteral struct{ value any }

func (n *exprLiteral) eval(s *evalState, _ map[string]any) (any, error) {
	if err := s.tick(); err != nil {
		return nil, err
	}
	return n.value, nil
}

type exprPath struct{ path []string }

func (n *exprPath) eval(s *evalState, data map[string]any) (any, error) {
	if err := s.tick(); err != nil {
		return nil, err
	}
	var current any = data
	for _, part := range n.path {
		switch value := current.(type) {
		case map[string]any:
			next, ok := value[part]
			if !ok {
				return nil, fmt.Errorf("%w: missing path .%s", ErrEvalExpression, strings.Join(n.path, "."))
			}
			current = next
		case map[string]string:
			next, ok := value[part]
			if !ok {
				return nil, fmt.Errorf("%w: missing path .%s", ErrEvalExpression, strings.Join(n.path, "."))
			}
			current = next
		default:
			return nil, fmt.Errorf("%w: path .%s is not a map", ErrEvalExpression, strings.Join(n.path, "."))
		}
	}
	return current, nil
}

type exprUnary struct {
	op    string
	child exprNode
}

func (n *exprUnary) eval(s *evalState, data map[string]any) (any, error) {
	if err := s.tick(); err != nil {
		return nil, err
	}
	v, err := n.child.eval(s, data)
	if err != nil {
		return nil, err
	}
	switch n.op {
	case "not", "!":
		return !isTruthy(v), nil
	case "-":
		num, ok := toNumber(v)
		if !ok {
			return nil, fmt.Errorf("%w: unary minus requires a number", ErrEvalExpression)
		}
		return normalizeNumber(-num), nil
	default:
		return nil, fmt.Errorf("%w: unknown unary operator %q", ErrEvalExpression, n.op)
	}
}

type exprBinary struct {
	op          string
	left, right exprNode
}

func (n *exprBinary) eval(s *evalState, data map[string]any) (any, error) {
	if err := s.tick(); err != nil {
		return nil, err
	}
	if n.op == "and" || n.op == "&&" {
		left, err := n.left.eval(s, data)
		if err != nil {
			return nil, err
		}
		if !isTruthy(left) {
			return false, nil
		}
		right, err := n.right.eval(s, data)
		if err != nil {
			return nil, err
		}
		return isTruthy(right), nil
	}
	if n.op == "or" || n.op == "||" {
		left, err := n.left.eval(s, data)
		if err != nil {
			return nil, err
		}
		if isTruthy(left) {
			return true, nil
		}
		right, err := n.right.eval(s, data)
		if err != nil {
			return nil, err
		}
		return isTruthy(right), nil
	}
	left, err := n.left.eval(s, data)
	if err != nil {
		return nil, err
	}
	right, err := n.right.eval(s, data)
	if err != nil {
		return nil, err
	}
	switch n.op {
	case "==":
		return compareEqual(left, right), nil
	case "!=":
		return !compareEqual(left, right), nil
	case "<", "<=", ">", ">=":
		a, aok := toNumber(left)
		b, bok := toNumber(right)
		if !aok || !bok {
			la, lb := stringify(left), stringify(right)
			switch n.op {
			case "<":
				return la < lb, nil
			case "<=":
				return la <= lb, nil
			case ">":
				return la > lb, nil
			default:
				return la >= lb, nil
			}
		}
		switch n.op {
		case "<":
			return a < b, nil
		case "<=":
			return a <= b, nil
		case ">":
			return a > b, nil
		default:
			return a >= b, nil
		}
	case "in":
		result, err := evalFunction("in", []any{right, left})
		if err != nil {
			return nil, err
		}
		return result, nil
	case "+":
		if ls, ok := left.(string); ok {
			return ls + stringify(right), nil
		}
		a, aok := toNumber(left)
		b, bok := toNumber(right)
		if !aok || !bok {
			return nil, fmt.Errorf("%w: + requires numbers or string", ErrEvalExpression)
		}
		return normalizeNumber(a + b), nil
	case "-", "*", "/", "%":
		a, aok := toNumber(left)
		b, bok := toNumber(right)
		if !aok || !bok {
			return nil, fmt.Errorf("%w: %s requires numbers", ErrEvalExpression, n.op)
		}
		switch n.op {
		case "-":
			return normalizeNumber(a - b), nil
		case "*":
			return normalizeNumber(a * b), nil
		case "/":
			if b == 0 {
				return nil, fmt.Errorf("%w: division by zero", ErrEvalExpression)
			}
			return normalizeNumber(a / b), nil
		default:
			if b == 0 {
				return nil, fmt.Errorf("%w: modulo by zero", ErrEvalExpression)
			}
			return normalizeNumber(math.Mod(a, b)), nil
		}
	default:
		return nil, fmt.Errorf("%w: unknown operator %q", ErrEvalExpression, n.op)
	}
}

func compareEqual(a, b any) bool {
	an, aok := toNumber(a)
	bn, bok := toNumber(b)
	if aok && bok {
		return an == bn
	}
	return stringify(a) == stringify(b)
}

type exprCall struct {
	name string
	args []exprNode
}

func (n *exprCall) eval(s *evalState, data map[string]any) (any, error) {
	if err := s.tick(); err != nil {
		return nil, err
	}
	args := make([]any, len(n.args))
	for i, arg := range n.args {
		v, err := arg.eval(s, data)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	return evalFunction(n.name, args)
}

// EvalExpression 在限制与纯函数白名单内求值表达式。
func EvalExpression(src string, data map[string]any, limits EvalLimits) (any, error) {
	node, err := parseExpression(src)
	if err != nil {
		return nil, err
	}
	state := &evalState{limits: limits.normalize()}
	if err := state.tick(); err != nil {
		return nil, err
	}
	result, err := node.eval(state, data)
	if err != nil {
		return nil, err
	}
	if text, ok := result.(string); ok {
		if _, err := checkOutputBytes(text, state.limits.MaxOutputBytes); err != nil {
			return nil, err
		}
	}
	return result, nil
}
