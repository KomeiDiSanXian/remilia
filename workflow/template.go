package workflow

import (
	"bytes"
	"fmt"
	"text/template"
	"text/template/parse"
)

// compiledTemplate 是校验阶段预编译的受限模板。
//
// 模板只允许使用白名单确定性函数；禁止 define/block/template 调用与 call
// 内建函数，数据只包含执行层构造的纯 map/切片/标量，不含秘密或可调用对象。
type compiledTemplate struct {
	raw  string
	tmpl *template.Template
}

func compileTemplate(raw string, maxBytes int) (*compiledTemplate, error) {
	if maxBytes > 0 && len(raw) > maxBytes {
		return nil, fmt.Errorf("%w: template size %d exceeds limit %d", ErrEvalTemplate, len(raw), maxBytes)
	}
	tmpl, err := template.New("workflow").
		Option("missingkey=error").
		Funcs(templateFuncs()).
		Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEvalTemplate, err)
	}
	// define/block 会创建额外模板；拒绝多模板文档，防止通过模板调用绕过限制。
	templates := tmpl.Templates()
	if len(templates) != 1 || templates[0].Name() != "workflow" {
		return nil, fmt.Errorf("%w: template/define/block invocations are not allowed", ErrEvalTemplate)
	}
	if tmpl.Root == nil {
		return nil, fmt.Errorf("%w: empty template tree", ErrEvalTemplate)
	}
	if err := validateTemplateNode(tmpl.Root); err != nil {
		return nil, err
	}
	return &compiledTemplate{raw: raw, tmpl: tmpl}, nil
}

func validateTemplateNode(node parse.Node) error {
	if node == nil {
		return nil
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return nil
		}
		for _, child := range n.Nodes {
			if err := validateTemplateNode(child); err != nil {
				return err
			}
		}
	case *parse.ActionNode:
		return validateTemplateNode(n.Pipe)
	case *parse.PipeNode:
		if n == nil {
			return nil
		}
		for _, decl := range n.Decl {
			if err := validateTemplateNode(decl); err != nil {
				return err
			}
		}
		for _, cmd := range n.Cmds {
			if err := validateTemplateNode(cmd); err != nil {
				return err
			}
		}
	case *parse.CommandNode:
		if n == nil {
			return nil
		}
		for _, arg := range n.Args {
			if err := validateTemplateNode(arg); err != nil {
				return err
			}
		}
	case *parse.IdentifierNode:
		if !allowedTemplateIdentifier(n.Ident) {
			return fmt.Errorf("%w: function %q is not allowed", ErrEvalTemplate, n.Ident)
		}
	case *parse.ChainNode:
		return validateTemplateNode(n.Node)
	case *parse.TemplateNode:
		return fmt.Errorf("%w: template invocation is not allowed", ErrEvalTemplate)
	case *parse.IfNode:
		return validateBranch(&n.BranchNode)
	case *parse.RangeNode:
		return validateBranch(&n.BranchNode)
	case *parse.WithNode:
		return validateBranch(&n.BranchNode)
	case *parse.FieldNode, *parse.VariableNode, *parse.DotNode, *parse.NilNode,
		*parse.BoolNode, *parse.NumberNode, *parse.StringNode, *parse.TextNode,
		*parse.BreakNode, *parse.ContinueNode, *parse.CommentNode:
		return nil
	default:
		return fmt.Errorf("%w: unsupported template node %T", ErrEvalTemplate, node)
	}
	return nil
}

func validateBranch(branch *parse.BranchNode) error {
	if branch == nil {
		return nil
	}
	if err := validateTemplateNode(branch.Pipe); err != nil {
		return err
	}
	if err := validateTemplateNode(branch.List); err != nil {
		return err
	}
	return validateTemplateNode(branch.ElseList)
}

func allowedTemplateIdentifier(name string) bool {
	if isAllowedFunction(name) {
		return true
	}
	switch name {
	case "and", "or", "not", "eq", "ne", "lt", "le", "gt", "ge",
		"len", "index", "slice", "print", "printf", "println",
		"html", "js", "urlquery":
		return true
	default:
		return false
	}
}

type limitedBuffer struct {
	state *evalState
	buf   bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if err := b.state.tick(); err != nil {
		return 0, err
	}
	if max := b.state.limits.MaxOutputBytes; max > 0 && b.buf.Len()+len(p) > max {
		return 0, fmt.Errorf("%w: template output exceeds %d bytes", ErrEvalLimit, max)
	}
	return b.buf.Write(p)
}

// render 在限制内执行模板；data 必须是纯 map/切片/标量。
func (t *compiledTemplate) render(data map[string]any, limits EvalLimits) (string, error) {
	if t == nil || t.tmpl == nil {
		return "", fmt.Errorf("%w: template is not compiled", ErrEvalTemplate)
	}
	state := &evalState{limits: limits.normalize()}
	if err := state.tick(); err != nil {
		return "", err
	}
	clone, err := t.tmpl.Clone()
	if err != nil {
		return "", fmt.Errorf("%w: clone template: %v", ErrEvalTemplate, err)
	}
	funcs := template.FuncMap{}
	for _, name := range allowedFunctionNames() {
		n := name
		funcs[n] = func(args ...any) (any, error) {
			if err := state.tick(); err != nil {
				return nil, err
			}
			result, err := evalFunction(n, args)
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
	}
	clone.Funcs(funcs)
	w := &limitedBuffer{state: state}
	if err := clone.Execute(w, data); err != nil {
		return "", err
	}
	out := w.buf.String()
	return checkOutputBytes(out, state.limits.MaxOutputBytes)
}

func allowedFunctionNames() []string {
	return []string{
		"upper", "lower", "trim", "trimPrefix", "trimSuffix", "replace",
		"split", "join", "contains", "hasPrefix", "hasSuffix", "in",
		"len", "default", "coalesce", "add", "sub", "mul", "div", "mod",
		"min", "max", "atoi", "string", "toJSON", "sha256",
	}
}

// RenderTemplate 是公开的安全模板渲染入口（校验调用方自备的纯数据）。
func RenderTemplate(raw string, data map[string]any, limits EvalLimits) (string, error) {
	tmpl, err := compileTemplate(raw, 0)
	if err != nil {
		return "", err
	}
	return tmpl.render(data, limits)
}
