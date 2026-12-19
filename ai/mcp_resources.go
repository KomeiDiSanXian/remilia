package ai

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// MCPResource 是 resources/list 返回的资源元数据（#585）。
type MCPResource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
	Size        int64  `json:"size,omitempty"`
}

// MCPResourceTemplate 是 resources/templates/list 返回的模板元数据（#585）。
type MCPResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// MCPResourceContent 是 resources/read 返回的单个内容块。
type MCPResourceContent struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// MCPResourceReadResult 是 resources/read 的有界、已脱敏结果。
type MCPResourceReadResult struct {
	Contents []MCPResourceContent `json:"contents"`
}

// MCPPromptArgument 是 prompts/list 声明的参数定义。
type MCPPromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// MCPPrompt 是 prompts/list 返回的提示词元数据。
type MCPPrompt struct {
	Name        string              `json:"name"`
	Title       string              `json:"title,omitempty"`
	Description string              `json:"description,omitempty"`
	Arguments   []MCPPromptArgument `json:"arguments,omitempty"`
}

// MCPPromptMessage 是 prompts/get 返回的消息。
type MCPPromptMessage struct {
	Role    string     `json:"role"`
	Content MCPContent `json:"content"`
}

// MCPPromptResult 是 prompts/get 的有界、已脱敏结果。
type MCPPromptResult struct {
	Description string             `json:"description,omitempty"`
	Messages    []MCPPromptMessage `json:"messages"`
}

func forbiddenMCPScheme(scheme string) bool {
	switch scheme {
	case "data", "javascript", "vbscript":
		return true
	default:
		return false
	}
}

// ValidateMCPResourceURI 校验资源 URI 的语法、长度、控制字符与被禁止的 scheme。
// 它不访问网络、不读取本地文件；允许列表/模板策略由调用方进一步校验。
func ValidateMCPResourceURI(uri string) error {
	if uri == "" {
		return fmt.Errorf("%w: resource uri is empty", ErrMCPProtocol)
	}
	if !utf8.ValidString(uri) {
		return fmt.Errorf("%w: resource uri is not valid UTF-8", ErrMCPProtocol)
	}
	if len(uri) > maxMCPResourceURILength {
		return fmt.Errorf("%w: resource uri exceeds %d bytes", ErrMCPProtocol, maxMCPResourceURILength)
	}
	for _, r := range uri {
		if r <= 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: resource uri contains whitespace/control characters", ErrMCPProtocol)
		}
	}
	u, err := url.Parse(uri)
	if err != nil {
		return fmt.Errorf("%w: invalid resource uri: %v", ErrMCPProtocol, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "" || !validMCPScheme(scheme) {
		return fmt.Errorf("%w: resource uri requires a valid scheme", ErrMCPProtocol)
	}
	if forbiddenMCPScheme(scheme) {
		return fmt.Errorf("%w: resource uri scheme %q is not allowed", ErrMCPProtocol, scheme)
	}
	if u.User != nil {
		return fmt.Errorf("%w: resource uri must not contain credentials", ErrMCPProtocol)
	}
	return nil
}

// ValidateMCPResourceTemplate 校验资源 URI 模板（RFC6570 常用语法）并拒绝危险 scheme。
func ValidateMCPResourceTemplate(template string) error {
	if template == "" {
		return fmt.Errorf("%w: resource template is empty", ErrMCPProtocol)
	}
	if !utf8.ValidString(template) {
		return fmt.Errorf("%w: resource template is not valid UTF-8", ErrMCPProtocol)
	}
	if len(template) > maxMCPResourceURILength {
		return fmt.Errorf("%w: resource template exceeds %d bytes", ErrMCPProtocol, maxMCPResourceURILength)
	}
	for _, r := range template {
		if r <= 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: resource template contains whitespace/control characters", ErrMCPProtocol)
		}
	}
	colon := strings.IndexByte(template, ':')
	if colon <= 0 {
		return fmt.Errorf("%w: resource template requires a scheme", ErrMCPProtocol)
	}
	scheme := strings.ToLower(template[:colon])
	if !validMCPScheme(scheme) {
		return fmt.Errorf("%w: resource template scheme is invalid", ErrMCPProtocol)
	}
	if forbiddenMCPScheme(scheme) {
		return fmt.Errorf("%w: resource template scheme %q is not allowed", ErrMCPProtocol, scheme)
	}
	inVar := false
	varName := false
	for _, r := range template[colon+1:] {
		switch {
		case r == '{':
			if inVar {
				return fmt.Errorf("%w: nested resource template expression", ErrMCPProtocol)
			}
			inVar = true
			varName = false
			// 允许 RFC6570 operator 前缀（+ # . / ; ? &）。
			continue
		case r == '}':
			if !inVar || !varName {
				return fmt.Errorf("%w: empty or unbalanced resource template expression", ErrMCPProtocol)
			}
			inVar = false
			varName = false
			continue
		case inVar:
			if isMCPSchemeRune(r) && varName {
				continue
			}
			if isMCPTemplateVarRune(r) {
				varName = true
				continue
			}
			if varName && (r == '*' || r == ':' || r == ',' || r == '.' || r == '-') {
				continue
			}
			if !varName && strings.ContainsRune("+#./;?&", r) {
				continue
			}
			return fmt.Errorf("%w: invalid resource template expression", ErrMCPProtocol)
		}
	}
	if inVar {
		return fmt.Errorf("%w: unclosed resource template expression", ErrMCPProtocol)
	}
	return nil
}

func validMCPScheme(scheme string) bool {
	if scheme == "" || len(scheme) > 32 {
		return false
	}
	for i, r := range scheme {
		if i == 0 {
			if r < 'a' || r > 'z' {
				return false
			}
			continue
		}
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '+' && r != '-' && r != '.' {
			return false
		}
	}
	return true
}

func isMCPSchemeRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func isMCPTemplateVarRune(r rune) bool {
	return isMCPSchemeRune(r) || r == '_' || r == '.' || r == '-'
}

func validateMCPPromptName(name string) error {
	if name == "" || len(name) > maxMCPPromptNameLength {
		return fmt.Errorf("%w: prompt name must be non-empty and <= %d bytes", ErrMCPProtocol, maxMCPPromptNameLength)
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("%w: prompt name is not valid UTF-8", ErrMCPProtocol)
	}
	for _, r := range name {
		if r <= 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: prompt name contains whitespace/control characters", ErrMCPProtocol)
		}
	}
	return nil
}

func validateMCPPromptArgumentName(name string) error {
	if name == "" || len(name) > 128 || !utf8.ValidString(name) {
		return fmt.Errorf("%w: prompt argument name is invalid", ErrMCPProtocol)
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') &&
			r != '_' && r != '-' && r != '.' {
			return fmt.Errorf("%w: prompt argument name is invalid", ErrMCPProtocol)
		}
	}
	return nil
}

func validateMCPPromptArgumentValue(name, value string) error {
	if len(value) > maxMCPPromptArgumentValueLen {
		return fmt.Errorf("%w: prompt argument %q exceeds %d bytes", ErrMCPProtocol, name, maxMCPPromptArgumentValueLen)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: prompt argument %q is not valid UTF-8", ErrMCPProtocol, name)
	}
	for _, r := range value {
		if r == 0 || (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || r == 0x7f {
			return fmt.Errorf("%w: prompt argument %q contains control characters", ErrMCPProtocol, name)
		}
	}
	return nil
}

func mcpLineCount(text string) int {
	if text == "" {
		return 0
	}
	return strings.Count(text, "\n") + 1
}

// Resources 调用 resources/list 并按 nextCursor 分页，返回按 URI 排序去重的资源。
func (c *MCPClient) Resources(ctx context.Context) ([]MCPResource, error) {
	if c == nil {
		return nil, errors.New("ai: mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureCallable(ctx); err != nil {
		return nil, err
	}
	limits := c.resourceLimits
	maxItems := limits.maxResources
	if maxItems <= 0 {
		maxItems = maxMCPResources
	}
	seenCursors := make(map[string]bool)
	var collected []MCPResource
	cursor := ""
	for range maxMCPResourcePages {
		params := struct {
			Cursor string `json:"cursor,omitempty"`
		}{Cursor: cursor}
		raw, err := c.call(ctx, "resources/list", params)
		if err != nil {
			return nil, err
		}
		var result struct {
			Resources  []MCPResource    `json:"resources"`
			NextCursor jsonx.RawMessage `json:"nextCursor,omitempty"`
		}
		if err := jsonx.Unmarshal(raw, &result); err != nil {
			return nil, c.wrapCallError(ctx, "resources/list", fmt.Errorf("%w: decode: %w", ErrMCPProtocol, err))
		}
		nextCursor, err := parseMCPCursor(result.NextCursor)
		if err != nil {
			return nil, c.wrapCallError(ctx, "resources/list", err)
		}
		for _, item := range result.Resources {
			if err := validateMCPResourceMetadata(item); err != nil {
				return nil, c.wrapCallError(ctx, "resources/list", err)
			}
			if len(collected)+1 > maxItems {
				return nil, c.wrapCallError(ctx, "resources/list", fmt.Errorf("%w: %w: resource count exceeds %d", ErrMCPProtocol, ErrMCPLimit, maxItems))
			}
			item = c.sanitizeMCPResource(item)
			collected = append(collected, item)
		}
		if nextCursor == "" {
			return dedupeSortMCPResources(collected), nil
		}
		if seenCursors[nextCursor] || nextCursor == cursor {
			return nil, c.wrapCallError(ctx, "resources/list", fmt.Errorf("%w: pagination cursor loop detected", ErrMCPProtocol))
		}
		seenCursors[nextCursor] = true
		cursor = nextCursor
	}
	return nil, c.wrapCallError(ctx, "resources/list", fmt.Errorf("%w: %w: page count exceeds %d", ErrMCPProtocol, ErrMCPLimit, maxMCPResourcePages))
}

func validateMCPResourceMetadata(item MCPResource) error {
	if err := ValidateMCPResourceURI(item.URI); err != nil {
		return err
	}
	if item.Name == "" || len(item.Name) > 256 || !utf8.ValidString(item.Name) {
		return fmt.Errorf("%w: resource name is invalid", ErrMCPProtocol)
	}
	if len(item.Title) > 512 || len(item.Description) > 4096 || len(item.MIMEType) > 256 {
		return fmt.Errorf("%w: %w: resource metadata exceeds bounds", ErrMCPProtocol, ErrMCPLimit)
	}
	if item.Size < 0 {
		return fmt.Errorf("%w: resource size is negative", ErrMCPProtocol)
	}
	return nil
}

func (c *MCPClient) sanitizeMCPResource(item MCPResource) MCPResource {
	item.Title = c.redactor.redact(item.Title)
	item.Description = c.redactor.redact(item.Description)
	return item
}

func dedupeSortMCPResources(resources []MCPResource) []MCPResource {
	if len(resources) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(resources))
	out := make([]MCPResource, 0, len(resources))
	for _, item := range resources {
		if seen[item.URI] {
			continue
		}
		seen[item.URI] = true
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].URI != out[j].URI {
			return out[i].URI < out[j].URI
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// ResourceTemplates 调用 resources/templates/list 并按 nextCursor 分页，返回按模板排序去重的列表。
func (c *MCPClient) ResourceTemplates(ctx context.Context) ([]MCPResourceTemplate, error) {
	if c == nil {
		return nil, errors.New("ai: mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureCallable(ctx); err != nil {
		return nil, err
	}
	seenCursors := make(map[string]bool)
	var collected []MCPResourceTemplate
	cursor := ""
	for range maxMCPResourcePages {
		params := struct {
			Cursor string `json:"cursor,omitempty"`
		}{Cursor: cursor}
		raw, err := c.call(ctx, "resources/templates/list", params)
		if err != nil {
			return nil, err
		}
		var result struct {
			ResourceTemplates []MCPResourceTemplate `json:"resourceTemplates"`
			NextCursor        jsonx.RawMessage      `json:"nextCursor,omitempty"`
		}
		if err := jsonx.Unmarshal(raw, &result); err != nil {
			return nil, c.wrapCallError(ctx, "resources/templates/list", fmt.Errorf("%w: decode: %w", ErrMCPProtocol, err))
		}
		nextCursor, err := parseMCPCursor(result.NextCursor)
		if err != nil {
			return nil, c.wrapCallError(ctx, "resources/templates/list", err)
		}
		for _, item := range result.ResourceTemplates {
			if err := ValidateMCPResourceTemplate(item.URITemplate); err != nil {
				return nil, c.wrapCallError(ctx, "resources/templates/list", err)
			}
			if item.Name == "" || len(item.Name) > 256 || len(item.Title) > 512 || len(item.Description) > 4096 || len(item.MIMEType) > 256 {
				return nil, c.wrapCallError(ctx, "resources/templates/list", fmt.Errorf("%w: %w: resource template metadata exceeds bounds", ErrMCPProtocol, ErrMCPLimit))
			}
			if len(collected)+1 > maxMCPResourceTemplates {
				return nil, c.wrapCallError(ctx, "resources/templates/list", fmt.Errorf("%w: %w: template count exceeds %d", ErrMCPProtocol, ErrMCPLimit, maxMCPResourceTemplates))
			}
			item.Title = c.redactor.redact(item.Title)
			item.Description = c.redactor.redact(item.Description)
			collected = append(collected, item)
		}
		if nextCursor == "" {
			return dedupeSortMCPResourceTemplates(collected), nil
		}
		if seenCursors[nextCursor] || nextCursor == cursor {
			return nil, c.wrapCallError(ctx, "resources/templates/list", fmt.Errorf("%w: pagination cursor loop detected", ErrMCPProtocol))
		}
		seenCursors[nextCursor] = true
		cursor = nextCursor
	}
	return nil, c.wrapCallError(ctx, "resources/templates/list", fmt.Errorf("%w: %w: page count exceeds %d", ErrMCPProtocol, ErrMCPLimit, maxMCPResourcePages))
}

func dedupeSortMCPResourceTemplates(templates []MCPResourceTemplate) []MCPResourceTemplate {
	if len(templates) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(templates))
	out := make([]MCPResourceTemplate, 0, len(templates))
	for _, item := range templates {
		if seen[item.URITemplate] {
			continue
		}
		seen[item.URITemplate] = true
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].URITemplate != out[j].URITemplate {
			return out[i].URITemplate < out[j].URITemplate
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// ReadResource 调用 resources/read 读取单个资源；响应大小/行数/内容受配置边界约束，
// 文本与错误经脱敏，畸形或超限响应返回 ErrMCPProtocol/ErrMCPLimit。
func (c *MCPClient) ReadResource(ctx context.Context, uri string) (MCPResourceReadResult, error) {
	if c == nil {
		return MCPResourceReadResult{}, errors.New("ai: mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureCallable(ctx); err != nil {
		return MCPResourceReadResult{}, err
	}
	if err := ValidateMCPResourceURI(uri); err != nil {
		return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", err)
	}
	params := struct {
		URI string `json:"uri"`
	}{URI: uri}
	raw, err := c.call(ctx, "resources/read", params)
	if err != nil {
		return MCPResourceReadResult{}, err
	}
	var result MCPResourceReadResult
	if err := jsonx.Unmarshal(raw, &result); err != nil {
		return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", fmt.Errorf("%w: decode: %w", ErrMCPProtocol, err))
	}
	if len(result.Contents) == 0 {
		return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", fmt.Errorf("%w: result has no contents", ErrMCPProtocol))
	}
	maxBytes := c.resourceLimits.maxResourceBytes
	maxLines := c.resourceLimits.maxResourceLines
	var totalBytes int64
	totalLines := 0
	for i := range result.Contents {
		item := &result.Contents[i]
		if err := ValidateMCPResourceURI(item.URI); err != nil {
			return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", err)
		}
		if len(item.MIMEType) > 256 {
			return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", fmt.Errorf("%w: %w: content mimeType exceeds bounds", ErrMCPProtocol, ErrMCPLimit))
		}
		if item.Text == "" && item.Blob == "" {
			return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", fmt.Errorf("%w: content has neither text nor blob", ErrMCPProtocol))
		}
		if item.Text != "" && item.Blob != "" {
			return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", fmt.Errorf("%w: content has both text and blob", ErrMCPProtocol))
		}
		if item.Blob != "" {
			decoded, derr := base64.StdEncoding.DecodeString(item.Blob)
			if derr != nil {
				return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", fmt.Errorf("%w: content blob is not valid base64", ErrMCPProtocol))
			}
			totalBytes += int64(len(decoded))
		} else {
			totalBytes += int64(len(item.Text))
			totalLines += mcpLineCount(item.Text)
		}
		if maxBytes > 0 && totalBytes > maxBytes {
			return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", fmt.Errorf("%w: %w: resource content exceeds %d bytes", ErrMCPProtocol, ErrMCPLimit, maxBytes))
		}
		if maxLines > 0 && totalLines > maxLines {
			return MCPResourceReadResult{}, c.wrapCallError(ctx, "resources/read", fmt.Errorf("%w: %w: resource content exceeds %d lines", ErrMCPProtocol, ErrMCPLimit, maxLines))
		}
		item.Text = c.redactor.redact(item.Text)
		item.Blob = c.redactor.redact(item.Blob)
	}
	return result, nil
}

// Prompts 调用 prompts/list 并分页，返回按名称排序去重的提示词定义。
func (c *MCPClient) Prompts(ctx context.Context) ([]MCPPrompt, error) {
	if c == nil {
		return nil, errors.New("ai: mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureCallable(ctx); err != nil {
		return nil, err
	}
	limits := c.resourceLimits
	maxPrompts := limits.maxPrompts
	if maxPrompts <= 0 {
		maxPrompts = maxMCPPrompts
	}
	maxPages := limits.maxPromptPages
	if maxPages <= 0 {
		maxPages = maxMCPPromptPages
	}
	seenCursors := make(map[string]bool)
	var collected []MCPPrompt
	cursor := ""
	for page := 0; page < maxPages; page++ {
		params := struct {
			Cursor string `json:"cursor,omitempty"`
		}{Cursor: cursor}
		raw, err := c.call(ctx, "prompts/list", params)
		if err != nil {
			return nil, err
		}
		var result struct {
			Prompts    []MCPPrompt      `json:"prompts"`
			NextCursor jsonx.RawMessage `json:"nextCursor,omitempty"`
		}
		if err := jsonx.Unmarshal(raw, &result); err != nil {
			return nil, c.wrapCallError(ctx, "prompts/list", fmt.Errorf("%w: decode: %w", ErrMCPProtocol, err))
		}
		nextCursor, err := parseMCPCursor(result.NextCursor)
		if err != nil {
			return nil, c.wrapCallError(ctx, "prompts/list", err)
		}
		for _, item := range result.Prompts {
			if err := validateMCPPromptMetadata(item); err != nil {
				return nil, c.wrapCallError(ctx, "prompts/list", err)
			}
			if len(collected)+1 > maxPrompts {
				return nil, c.wrapCallError(ctx, "prompts/list", fmt.Errorf("%w: %w: prompt count exceeds %d", ErrMCPProtocol, ErrMCPLimit, maxPrompts))
			}
			item.Title = c.redactor.redact(item.Title)
			item.Description = c.redactor.redact(item.Description)
			for i := range item.Arguments {
				item.Arguments[i].Description = c.redactor.redact(item.Arguments[i].Description)
			}
			collected = append(collected, item)
		}
		if nextCursor == "" {
			return dedupeSortMCPPrompts(collected), nil
		}
		if seenCursors[nextCursor] || nextCursor == cursor {
			return nil, c.wrapCallError(ctx, "prompts/list", fmt.Errorf("%w: pagination cursor loop detected", ErrMCPProtocol))
		}
		seenCursors[nextCursor] = true
		cursor = nextCursor
	}
	return nil, c.wrapCallError(ctx, "prompts/list", fmt.Errorf("%w: %w: page count exceeds %d", ErrMCPProtocol, ErrMCPLimit, maxPages))
}

func validateMCPPromptMetadata(item MCPPrompt) error {
	if err := validateMCPPromptName(item.Name); err != nil {
		return err
	}
	if len(item.Title) > 512 || len(item.Description) > 4096 {
		return fmt.Errorf("%w: %w: prompt metadata exceeds bounds", ErrMCPProtocol, ErrMCPLimit)
	}
	if len(item.Arguments) > maxMCPPromptArguments {
		return fmt.Errorf("%w: %w: prompt arguments exceed %d", ErrMCPProtocol, ErrMCPLimit, maxMCPPromptArguments)
	}
	seen := make(map[string]bool, len(item.Arguments))
	for _, arg := range item.Arguments {
		if err := validateMCPPromptArgumentName(arg.Name); err != nil {
			return err
		}
		if seen[arg.Name] {
			return fmt.Errorf("%w: duplicate prompt argument %q", ErrMCPProtocol, arg.Name)
		}
		seen[arg.Name] = true
		if len(arg.Description) > 1024 {
			return fmt.Errorf("%w: %w: prompt argument description exceeds bounds", ErrMCPProtocol, ErrMCPLimit)
		}
	}
	return nil
}

func dedupeSortMCPPrompts(prompts []MCPPrompt) []MCPPrompt {
	if len(prompts) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(prompts))
	out := make([]MCPPrompt, 0, len(prompts))
	for _, item := range prompts {
		if seen[item.Name] {
			continue
		}
		seen[item.Name] = true
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetPrompt 调用 prompts/get 获取提示词消息；参数/响应经边界校验与脱敏。
func (c *MCPClient) GetPrompt(ctx context.Context, name string, args map[string]string) (MCPPromptResult, error) {
	if c == nil {
		return MCPPromptResult{}, errors.New("ai: mcp client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureCallable(ctx); err != nil {
		return MCPPromptResult{}, err
	}
	if err := validateMCPPromptName(name); err != nil {
		return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", err)
	}
	if len(args) > maxMCPPromptArguments {
		return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: too many prompt arguments", ErrMCPProtocol))
	}
	if len(args) > 0 {
		for key, value := range args {
			if err := validateMCPPromptArgumentName(key); err != nil {
				return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", err)
			}
			if err := validateMCPPromptArgumentValue(key, value); err != nil {
				return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", err)
			}
		}
	}
	params := struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments,omitempty"`
	}{Name: name, Arguments: args}
	raw, err := c.call(ctx, "prompts/get", params)
	if err != nil {
		return MCPPromptResult{}, err
	}
	var result MCPPromptResult
	if err := jsonx.Unmarshal(raw, &result); err != nil {
		return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: decode: %w", ErrMCPProtocol, err))
	}
	if len(result.Description) > 4096 {
		return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: %w: prompt description exceeds bounds", ErrMCPProtocol, ErrMCPLimit))
	}
	if len(result.Messages) == 0 || len(result.Messages) > maxMCPPromptMessages {
		return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: prompt messages count must be in [1, %d]", ErrMCPProtocol, maxMCPPromptMessages))
	}
	maxBytes := c.resourceLimits.maxPromptBytes
	maxLines := c.resourceLimits.maxPromptLines
	var totalBytes int64
	totalLines := 0
	for i := range result.Messages {
		msg := &result.Messages[i]
		if msg.Role != "user" && msg.Role != "assistant" {
			return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: prompt message role %q is invalid", ErrMCPProtocol, msg.Role))
		}
		content := &msg.Content
		if content.Type == "" || len(content.Type) > 64 || len(content.MIMEType) > 256 {
			return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: prompt message content metadata is invalid", ErrMCPProtocol))
		}
		if content.Type == "text" {
			if content.Text == "" {
				return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: text prompt content is empty", ErrMCPProtocol))
			}
			if content.Data != "" {
				return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: prompt content mixes text and data", ErrMCPProtocol))
			}
			if maxBytes > 0 && int64(len(content.Text)) > maxBytes {
				return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: %w: prompt content exceeds %d bytes", ErrMCPProtocol, ErrMCPLimit, maxBytes))
			}
			if maxLines > 0 && mcpLineCount(content.Text) > maxLines {
				return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: %w: prompt content exceeds %d lines", ErrMCPProtocol, ErrMCPLimit, maxLines))
			}
			totalBytes += int64(len(content.Text))
			totalLines += mcpLineCount(content.Text)
			content.Text = c.redactor.redact(content.Text)
		} else {
			if content.Text != "" {
				return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: non-text prompt content contains text", ErrMCPProtocol))
			}
			if content.Data == "" {
				return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: non-text prompt content has no data", ErrMCPProtocol))
			}
			decoded, derr := base64.StdEncoding.DecodeString(content.Data)
			if derr != nil {
				return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: prompt content data is not valid base64", ErrMCPProtocol))
			}
			totalBytes += int64(len(decoded))
			content.Data = c.redactor.redact(content.Data)
		}
		if maxBytes > 0 && totalBytes > maxBytes {
			return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: %w: prompt content exceeds %d bytes", ErrMCPProtocol, ErrMCPLimit, maxBytes))
		}
		if maxLines > 0 && totalLines > maxLines {
			return MCPPromptResult{}, c.wrapCallError(ctx, "prompts/get", fmt.Errorf("%w: %w: prompt content exceeds %d lines", ErrMCPProtocol, ErrMCPLimit, maxLines))
		}
	}
	result.Description = c.redactor.redact(result.Description)
	return result, nil
}

// RenderMCPResourceContents 把资源读取结果渲染为有界脱敏文本（非文本 blob 仅显示摘要）。
func RenderMCPResourceContents(contents []MCPResourceContent, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = maxMCPToolOutputBytes
	}
	var b strings.Builder
	for _, item := range contents {
		if item.Text != "" {
			b.WriteString(item.Text)
			if !strings.HasSuffix(item.Text, "\n") {
				b.WriteByte('\n')
			}
			continue
		}
		summary := "[binary"
		if item.MIMEType != "" {
			summary += " " + item.MIMEType
		}
		if decoded, err := base64.StdEncoding.DecodeString(item.Blob); err == nil {
			summary += " " + fmt.Sprint(len(decoded)) + " bytes"
		}
		b.WriteString(summary + "]\n")
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "（资源没有返回文本内容）"
	}
	if len(out) > maxBytes {
		cut := maxBytes
		for cut > 0 && !isUTF8Start(out[cut]) {
			cut--
		}
		out = out[:cut] + "\n…（结果已截断）"
	}
	return out
}

// RenderMCPPromptMessages 把提示词消息渲染为带角色标签的文本并应用大小/行数上限。
func RenderMCPPromptMessages(result MCPPromptResult) (string, error) {
	var b strings.Builder
	for _, msg := range result.Messages {
		b.WriteString("[" + msg.Role + "]\n")
		if msg.Content.Type == "text" {
			b.WriteString(msg.Content.Text)
			if !strings.HasSuffix(msg.Content.Text, "\n") {
				b.WriteByte('\n')
			}
		} else {
			fmt.Fprintf(&b, "[%s content omitted]\n", msg.Content.Type)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "", fmt.Errorf("%w: rendered prompt is empty", ErrMCPProtocol)
	}
	return out, nil
}
