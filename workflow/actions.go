package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/httpguard"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

func (x *Executor) aiService() AIService {
	if x.cfg.AIResolver != nil {
		if svc := x.cfg.AIResolver(); svc != nil {
			return svc
		}
	}
	return x.cfg.AI
}

func (x *Executor) httpClient() *http.Client {
	if x.cfg.HTTPClient != nil {
		if client := x.cfg.HTTPClient("workflow"); client != nil {
			return client
		}
	}
	if x != nil && x.defaultHTTP != nil {
		return x.defaultHTTP
	}
	return newDefaultWorkflowHTTPClient()
}

// newDefaultWorkflowHTTPClient 构造未注入 plugin.ServiceHTTPClient 时使用的默认
// 客户端：有界超时，并对每一跳重定向重新执行 parseHTTPURL 端点策略与同源限制。
// 调用方注入的 HTTPClient 保持原样，其重定向策略由调用方负责。
func newDefaultWorkflowHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       HardMaxRuleTimeout,
		CheckRedirect: checkWorkflowRedirect,
	}
}

// checkWorkflowRedirect 校验每一跳重定向：必须先通过 parseHTTPURL（仅 HTTPS
// 或回环 HTTP、禁止 userinfo/非 http(s)），且只允许与初始/上一跳同源
// （scheme/host/有效端口一致，拒绝 HTTPS→HTTP 降级与跨源跳转）。
// 任何拒绝都会先清空请求头，确保 secret:// 解析值与自定义头不会跨源或明文转发。
func checkWorkflowRedirect(req *http.Request, via []*http.Request) error {
	reject := func(err error) error {
		httpguard.ClearRequestHeaders(req)
		return err
	}
	if req == nil || req.URL == nil {
		return reject(fmt.Errorf("%w: invalid redirect", errUnsafeURL))
	}
	if len(via) >= httpguard.MaxRedirects {
		return reject(fmt.Errorf("%w: too many redirects", errUnsafeURL))
	}
	if _, err := parseHTTPURL(req.URL.String()); err != nil {
		return reject(err)
	}
	checkOrigin := func(from *url.URL) error {
		if from == nil {
			return nil
		}
		if httpguard.IsHTTPSDowngrade(from, req.URL) {
			return fmt.Errorf("%w: https downgrade redirect rejected", errUnsafeURL)
		}
		if !httpguard.SameOrigin(from, req.URL) {
			return fmt.Errorf("%w: cross-origin redirect rejected", errUnsafeURL)
		}
		return nil
	}
	if len(via) > 0 {
		if first := via[0]; first != nil {
			if err := checkOrigin(first.URL); err != nil {
				return reject(err)
			}
		}
		if last := via[len(via)-1]; last != nil {
			if err := checkOrigin(last.URL); err != nil {
				return reject(err)
			}
		}
	}
	return nil
}

// sanitizeWorkflowHTTPError 去除默认重定向策略错误外层的 *url.Error URL 包装，
// 避免重定向 Location 中的查询参数或临时凭据进入审计/日志/错误文本。
func sanitizeWorkflowHTTPError(err error) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, errUnsafeURL) {
		return err
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}

// doAction 执行一个真实动作；失败返回状态与错误（调用方负责审计/指标/死信）。
func (x *Executor) doAction(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, ca *compiledAction, index int, ev event.Event, data map[string]any, dry bool) (string, error) {
	action := ca.action
	switch action.Type {
	case ActionReply:
		text, err := x.renderTemplate(ctx, comp, ca.text, data)
		if err != nil {
			return "error", err
		}
		if text == "" {
			return "error", errors.New("workflow: rendered reply text is empty")
		}
		msg := effect.Message{}
		if action.Markdown {
			msg.Markdown = text
		} else {
			msg.Segments = []event.Segment{{Type: event.SegmentText, Text: text}}
		}
		if err := c.Emit(effect.ActionSend, msg); err != nil {
			return "error", err
		}
		return "ok", nil
	case ActionSend:
		text, err := x.renderTemplate(ctx, comp, ca.text, data)
		if err != nil {
			return "error", err
		}
		if text == "" {
			return "error", errors.New("workflow: rendered send text is empty")
		}
		chat := ev.Chat
		if ca.chatID != nil {
			chatID, err := x.renderTemplate(ctx, comp, ca.chatID, data)
			if err != nil {
				return "error", err
			}
			chatID = strings.TrimSpace(chatID)
			if chatID == "" {
				return "error", errors.New("workflow: rendered chat_id is empty")
			}
			chat = event.Chat{ID: chatID, IsGroup: ev.Chat.IsGroup && chatID == ev.Chat.ID}
		}
		msg := effect.Message{}
		if action.Markdown {
			msg.Markdown = text
		} else {
			msg.Segments = []event.Segment{{Type: event.SegmentText, Text: text}}
		}
		if err := c.EmitTo(chat, effect.ActionSend, msg); err != nil {
			return "error", err
		}
		return "ok", nil
	case ActionCommand:
		return x.doCommandAction(ctx, c, comp, cr, ca, index, ev, data)
	case ActionFSM:
		return x.doFSMAction(ctx, c, comp, ca, ev, data)
	case ActionAI:
		return x.doAIAction(ctx, c, comp, cr, ca, ev, data)
	case ActionHTTP:
		return x.doHTTPAction(ctx, comp, cr, ca, ev, data)
	case ActionState:
		if err := x.doStateAction(ctx, comp, ca, ev, data, dry); err != nil {
			return stateErrorStatus(err), err
		}
		return "ok", nil
	case ActionEgress:
		return x.doEgressAction(ctx, comp, cr, ca, ev, data)
	default:
		return "error", fmt.Errorf("workflow: unsupported action type %q", action.Type)
	}
}

func stateErrorStatus(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "error"
}

func (x *Executor) doCommandAction(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, ca *compiledAction, index int, ev event.Event, data map[string]any) (string, error) {
	action := ca.action
	exposed, ok := comp.exposedDefs[action.Command]
	if !ok {
		return "error", fmt.Errorf("workflow: command %q is not exposed", action.Command)
	}
	if len(exposed.Permissions) > 0 && !x.authorize(ctx, ev, exposed.Permissions...) {
		return "denied", fmt.Errorf("workflow: command %q requires exposure permission", action.Command)
	}
	if x.cfg.Engine == nil {
		return "error", errors.New("workflow: engine is unavailable for command action")
	}
	info, ok := findCommandInfo(x.cfg.Engine.Commands(), action.Command)
	if !ok {
		return "error", fmt.Errorf("workflow: exposed command %q is not registered", action.Command)
	}
	args := make([]string, 0, len(ca.args))
	for i, argTmpl := range ca.args {
		rendered, err := x.renderTemplate(ctx, comp, argTmpl, data)
		if err != nil {
			return "error", fmt.Errorf("workflow: command arg %d: %w", i, err)
		}
		args = append(args, rendered)
	}
	content := strings.TrimSpace(buildCommandActionContent(info.Prefix, action.Command, args))
	now := x.now().UTC()
	synthetic := ev
	synthetic.ID = "wf-cmd:" + trimHash(deterministicDigest(ev.DedupKey, ev.ID, cr.rule.ID, strconv.Itoa(index)), 24)
	synthetic.DedupKey = "wf-cmd:" + trimHash(deterministicDigest(ev.DedupKey, cr.rule.ID, strconv.Itoa(index)), 24)
	synthetic.NativeID = ""
	switch ev.Kind {
	case event.KindGroupMessage, event.KindPrivateMessage, event.KindGuildMessage:
	default:
		if ev.Chat.IsGroup {
			synthetic.Kind = event.KindGroupMessage
		} else {
			synthetic.Kind = event.KindPrivateMessage
		}
	}
	synthetic.Segments = []event.Segment{{Type: event.SegmentText, Text: content}}
	synthetic.Refs = nil
	synthetic.Caps = event.Caps{}
	synthetic.OccurredAt = now
	synthetic.ReceivedAt = now
	if synthetic.Tenant == "" {
		synthetic.Tenant = x.cfg.Account.Tenant
	}
	if synthetic.Platform == "" {
		synthetic.Platform = x.cfg.Account.Platform
	}
	if synthetic.Account == "" {
		synthetic.Account = x.cfg.Account.Account
	}
	nestedCtx := WithInvocationBypass(ctx)
	nestedCtx = withWorkflowDepth(nestedCtx, workflowDepth(ctx)+1, append(workflowStack(ctx), cr.rule.ID))
	nestedCtx = x.scopeContext(nestedCtx, ev, cr.rule.ID)
	if x.cfg.Emitter != nil {
		nestedCtx = engine.WithEmitter(nestedCtx, x.cfg.Emitter)
	}
	if err := x.cfg.Engine.Process(nestedCtx, synthetic); err != nil {
		return "error", err
	}
	return "ok", nil
}

func findCommandInfo(commands []engine.CommandInfo, name string) (engine.CommandInfo, bool) {
	for _, info := range commands {
		if info.Name == name {
			return info, true
		}
	}
	for _, info := range commands {
		if slices.Contains(info.Aliases, name) {
			return info, true
		}
	}
	return engine.CommandInfo{}, false
}

// buildCommandActionContent 构造 workflow command 动作合成的命令文本（#611）。
//
// 所有渲染后的参数都放在显式 `--` 结束 flag 解析之后，并逐个用双引号包住；
// 这样即使参数以 `-`/`--` 开头、为空、包含空白/换行/引号/反斜杠，经
// command.Parse 后仍精确还原为单个位置参数，不会合成 flag 或改写转义字符。
func buildCommandActionContent(prefix, command string, args []string) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteString(command)
	if len(args) == 0 {
		return b.String()
	}
	b.WriteString(" --")
	for _, arg := range args {
		b.WriteByte(' ')
		b.WriteString(quoteCommandArg(arg))
	}
	return b.String()
}

// quoteCommandArg 按 command.split 的引号/反斜杠语义编码单个参数（#611）。
// 双引号内仅反斜杠与双引号需要转义；换行/制表/回车等保持原字符，不再编码为
// `\n`/`\t`/`\r`（旧实现会被 split 还原成字母 n/t/r）。
func quoteCommandArg(arg string) string {
	var b strings.Builder
	b.Grow(len(arg) + 2)
	b.WriteByte('"')
	for i := 0; i < len(arg); i++ {
		c := arg[i]
		if c == '\\' || c == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	b.WriteByte('"')
	return b.String()
}

func (x *Executor) doFSMAction(ctx context.Context, c *engine.Context, comp *compiledDocument, ca *compiledAction, ev event.Event, data map[string]any) (string, error) {
	if x.cfg.FSM == nil {
		return "error", errors.New("workflow: fsm manager is unavailable")
	}
	stateName, err := x.renderTemplate(ctx, comp, ca.state, data)
	if err != nil {
		return "error", err
	}
	stateName = strings.TrimSpace(stateName)
	if !validStateName(stateName) {
		return "error", errors.New("workflow: rendered fsm state is invalid")
	}
	machine := ca.action.Machine
	machineDecl, declared := comp.machines[machine]
	if declared && !machineHasState(machineDecl, stateName) {
		return "error", fmt.Errorf("workflow: fsm state %q is not declared in machine %q", stateName, machine)
	}
	dataValues := make(map[string]any, len(ca.data))
	keys := make([]string, 0, len(ca.data))
	for key := range ca.data {
		keys = append(keys, key)
	}
	sortStrings(keys)
	for _, key := range keys {
		rendered, err := x.renderTemplate(ctx, comp, ca.data[key], data)
		if err != nil {
			return "error", fmt.Errorf("workflow: fsm data %s: %w", key, err)
		}
		dataValues[key] = rendered
	}
	session, err := x.cfg.FSM.Get(ctx, c, machine)
	switch {
	case err == nil:
		from := session.State
		if from == "" && declared {
			from = machineDecl.Initial
		}
		if declared && !machineTransitionAllowed(machineDecl, from, stateName) {
			return "error", fmt.Errorf("workflow: fsm machine %q transition %q -> %q is not allowed", machine, from, stateName)
		}
	case errors.Is(err, state.ErrNotFound):
		if declared && !machineTransitionAllowed(machineDecl, machineDecl.Initial, stateName) {
			return "error", fmt.Errorf("workflow: fsm machine %q transition %q -> %q is not allowed", machine, machineDecl.Initial, stateName)
		}
		session, err = x.cfg.FSM.Begin(ctx, c, machine)
		if err != nil {
			return "error", err
		}
	default:
		return "error", err
	}
	session.State = stateName
	for key, value := range dataValues {
		session.Set(key, value)
	}
	if err := x.cfg.FSM.Save(ctx, session); err != nil {
		return "error", err
	}
	return "ok", nil
}

// machineTransitionAllowed 校验声明式迁移表（若配置）：相同状态视为无操作，
// 否则要求存在 from -> to（from 支持 "*" 通配）的声明边。
func machineTransitionAllowed(machine Machine, from, to string) bool {
	if len(machine.Transitions) == 0 {
		return true
	}
	if from == to {
		return true
	}
	for _, tr := range machine.Transitions {
		if tr.To != to {
			continue
		}
		if tr.From == "*" || tr.From == from {
			return true
		}
	}
	return false
}

func (x *Executor) doAIAction(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, ca *compiledAction, ev event.Event, data map[string]any) (string, error) {
	action := ca.action
	if !x.authorize(ctx, ev, action.Permission) {
		return "denied", fmt.Errorf("workflow: AI action requires permission %q", action.Permission)
	}
	service := x.aiService()
	if service == nil {
		return "error", errors.New("workflow: ai service is unavailable")
	}
	prompt, err := x.renderTemplate(ctx, comp, ca.prompt, data)
	if err != nil {
		return "error", err
	}
	if strings.TrimSpace(prompt) == "" {
		return "error", errors.New("workflow: rendered AI prompt is empty")
	}
	system := ""
	if ca.system != nil {
		system, err = x.renderTemplate(ctx, comp, ca.system, data)
		if err != nil {
			return "error", err
		}
	}
	req := AIRequest{
		Account:   x.cfg.Account,
		ChatID:    ev.Chat.ID,
		UserID:    ev.Sender.ID,
		EventID:   ev.ID,
		RuleID:    cr.rule.ID,
		System:    system,
		Prompt:    prompt,
		Model:     action.Model,
		MaxTokens: action.MaxTokens,
		MaxOutput: comp.doc.Limits.MaxOutputBytes,
	}
	actionCtx := x.scopeContext(ctx, ev, cr.rule.ID)
	if ca.timeout > 0 {
		var cancel func()
		actionCtx, cancel = x.contextWithTimeout(actionCtx, minDuration(ca.timeout, comp.doc.Limits.RuleTimeout))
		defer cancel()
	}
	response, err := service.Complete(actionCtx, req)
	if err != nil {
		if actionCtx.Err() != nil && ctx.Err() == nil {
			return "timeout", err
		}
		return "error", err
	}
	if len(response) > comp.doc.Limits.MaxOutputBytes {
		return "error", fmt.Errorf("workflow: AI response exceeds %d bytes", comp.doc.Limits.MaxOutputBytes)
	}
	if ca.reply {
		if response == "" {
			response = "（没有返回内容）"
		}
		if err := c.Emit(effect.ActionSend, effect.Message{Markdown: response}); err != nil {
			return "error", err
		}
	}
	return "ok", nil
}

func (x *Executor) doHTTPAction(ctx context.Context, comp *compiledDocument, cr *compiledRule, ca *compiledAction, ev event.Event, data map[string]any) (string, error) {
	action := ca.action
	if action.Permission != "" && !x.authorize(ctx, ev, action.Permission) {
		return "denied", fmt.Errorf("workflow: http action requires permission %q", action.Permission)
	}
	rawURL, err := x.renderTemplate(ctx, comp, ca.url, data)
	if err != nil {
		return "error", err
	}
	if _, err := parseHTTPURL(rawURL); err != nil {
		return "error", err
	}
	var body []byte
	if ca.body != nil {
		rendered, err := x.renderTemplate(ctx, comp, ca.body, data)
		if err != nil {
			return "error", err
		}
		if len(rendered) > comp.doc.Limits.MaxHTTPBodyBytes {
			return "error", fmt.Errorf("workflow: http body exceeds %d bytes", comp.doc.Limits.MaxHTTPBodyBytes)
		}
		body = []byte(rendered)
	}
	actionCtx := x.scopeContext(ctx, ev, cr.rule.ID)
	if ca.timeout > 0 {
		var cancel func()
		actionCtx, cancel = x.contextWithTimeout(actionCtx, minDuration(ca.timeout, comp.doc.Limits.RuleTimeout))
		defer cancel()
	}
	req, err := http.NewRequestWithContext(actionCtx, action.Method, rawURL, bytes.NewReader(body))
	if err != nil {
		return "error", errors.New("workflow: build http request failed")
	}
	for _, header := range ca.headers {
		value := ""
		if header.literal {
			value = resolveSecretSegments(header.segments, comp.doc.Secrets)
		} else if header.tmpl != nil {
			value, err = x.renderTemplate(ctx, comp, header.tmpl, data)
			if err != nil {
				return "error", fmt.Errorf("workflow: http header %s: %w", header.name, err)
			}
		}
		req.Header.Set(header.name, value)
	}
	resp, err := x.httpClient().Do(req)
	if err != nil {
		status := "error"
		if actionCtx.Err() != nil && ctx.Err() == nil {
			status = "timeout"
		}
		return status, sanitizeWorkflowHTTPError(err)
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, int64(comp.doc.Limits.MaxHTTPBodyBytes)+1)
	dataRead, readErr := io.ReadAll(limited)
	if readErr != nil {
		return "error", readErr
	}
	if len(dataRead) > comp.doc.Limits.MaxHTTPBodyBytes {
		return "error", fmt.Errorf("workflow: http response exceeds %d bytes", comp.doc.Limits.MaxHTTPBodyBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "error", fmt.Errorf("workflow: http status %d", resp.StatusCode)
	}
	return "ok", nil
}

func (x *Executor) doStateAction(ctx context.Context, comp *compiledDocument, ca *compiledAction, ev event.Event, data map[string]any, dry bool) error {
	action := ca.action
	key, err := x.renderTemplate(ctx, comp, ca.stateKey, data)
	if err != nil {
		return err
	}
	if err := validateStateKey(key); err != nil {
		return err
	}
	fullKey := StateKey(action.Scope, x.cfg.Account, ev.Chat.ID, key)
	store := x.cfg.Store
	if dry || x.DryRun() {
		store = x.preview
	} else if x.cfg.StoreSwitch != nil {
		// 正常模式始终使用基础 store；dry-run 切换不影响真实写入。
		store = x.cfg.Store
	}
	var opts []state.Opt
	if ca.ttl > 0 {
		opts = append(opts, state.WithTTL(ca.ttl))
	}
	switch action.Op {
	case "set":
		value, err := x.renderTemplate(ctx, comp, ca.value, data)
		if err != nil {
			return err
		}
		return store.Put(ctx, DefaultNamespace, fullKey, []byte(value), opts...)
	case "delete":
		if err := store.Delete(ctx, DefaultNamespace, fullKey); err != nil && !errors.Is(err, state.ErrNotFound) {
			return err
		}
		return nil
	case "increment":
		return incrementStateValue(ctx, store, fullKey, action.Delta, ca.ttl)
	default:
		return fmt.Errorf("workflow: unsupported state op %q", action.Op)
	}
}

// stateIncrementMaxCASAttempts 限制 increment 的 CAS 重试次数，避免持续竞争下无限重试。
const stateIncrementMaxCASAttempts = 256

var errStateIncrementConflict = errors.New("workflow: state increment CAS conflict")

// incrementStateValue 使用 CAS 重试循环原子递增状态值（#567）。
//
// 读改写不使用 Get+Put：每次 Get 得到当前原始字节 old（缺失时为 nil），计算新值后
// 通过 CAS（带 TTL 时使用原子 CASWithTTL）提交；冲突时重新读取并重试，直到成功、
// 上下文取消或达到重试上限。TTL 语义与 set 一致：正值在 CAS 成功时刷新过期时间。
func incrementStateValue(ctx context.Context, store state.Store, fullKey string, delta int, ttl time.Duration) error {
	for range stateIncrementMaxCASAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := 0
		var old []byte
		raw, err := store.Get(ctx, DefaultNamespace, fullKey)
		if err == nil {
			parsed, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if parseErr != nil {
				return errors.New("workflow: state increment target is not an integer")
			}
			current = parsed
			// old 必须是存储中的原始字节，保留空白等格式以便 CAS 精确比较。
			old = raw
		} else if !errors.Is(err, state.ErrNotFound) {
			return err
		}
		candidate := []byte(strconv.Itoa(current + delta))
		var ok bool
		if ttl > 0 {
			ok, err = state.CASWithTTL(ctx, store, DefaultNamespace, fullKey, old, candidate, ttl)
		} else {
			ok, err = store.CAS(ctx, DefaultNamespace, fullKey, old, candidate)
		}
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		// 冲突后让出调度机会，下一次循环重新读取最新值。
		runtime.Gosched()
	}
	return fmt.Errorf("%w after %d attempts", errStateIncrementConflict, stateIncrementMaxCASAttempts)
}

func (x *Executor) doEgressAction(ctx context.Context, comp *compiledDocument, cr *compiledRule, ca *compiledAction, ev event.Event, data map[string]any) (string, error) {
	action := ca.action
	if action.Permission != "" && !x.authorize(ctx, ev, action.Permission) {
		return "denied", fmt.Errorf("workflow: egress action requires permission %q", action.Permission)
	}
	if x.cfg.Egress == nil {
		return "error", errors.New("workflow: egress publisher is unavailable")
	}
	text, err := x.renderTemplate(ctx, comp, ca.text, data)
	if err != nil {
		return "error", err
	}
	chatID := ev.Chat.ID
	if ca.chatID != nil {
		rendered, err := x.renderTemplate(ctx, comp, ca.chatID, data)
		if err != nil {
			return "error", err
		}
		chatID = strings.TrimSpace(rendered)
	}
	if chatID == "" {
		return "error", errors.New("workflow: egress chat_id is empty")
	}
	userID := ev.Sender.ID
	if ca.userID != nil {
		rendered, err := x.renderTemplate(ctx, comp, ca.userID, data)
		if err != nil {
			return "error", err
		}
		userID = strings.TrimSpace(rendered)
	}
	now := x.now().UTC()
	dedup := "wf-egress:" + trimHash(deterministicDigest(ev.DedupKey, cr.rule.ID, strconv.Itoa(ca.actionIndex())), 24)
	synth := event.Event{
		Schema:     event.SchemaVersion,
		ID:         dedup,
		DedupKey:   dedup,
		TraceID:    ev.TraceID,
		Tenant:     firstNonEmpty(ev.Tenant, x.cfg.Account.Tenant),
		Platform:   firstNonEmpty(ev.Platform, x.cfg.Account.Platform),
		Account:    firstNonEmpty(ev.Account, x.cfg.Account.Account),
		Kind:       event.Kind(action.Kind),
		OccurredAt: now,
		ReceivedAt: now,
		Seq:        ev.Seq,
		Chat:       event.Chat{ID: chatID, Name: ev.Chat.Name, IsGroup: ev.Chat.IsGroup && chatID == ev.Chat.ID},
		Sender:     event.User{ID: userID},
		Segments:   []event.Segment{{Type: event.SegmentText, Text: text}},
		Caps:       event.Caps{},
	}
	if err := synth.Validate(); err != nil {
		return "error", fmt.Errorf("workflow: build egress event: %w", err)
	}
	x.cfg.Egress.PublishEvent(x.scopeContext(ctx, ev, cr.rule.ID), synth)
	return "ok", nil
}

// actionIndex 在编译后保留配置下标；通过动作在规则内的位置传入。
func (a *compiledAction) actionIndex() int {
	if a == nil {
		return 0
	}
	return a.index
}

func (x *Executor) planAction(ctx context.Context, c *engine.Context, comp *compiledDocument, cr *compiledRule, ca *compiledAction, index int, ev event.Event, data map[string]any) PlannedAction {
	action := ca.action
	planned := PlannedAction{Index: index, Type: action.Type, Status: "planned"}
	redactor := comp.redactor
	fail := func(status string, err error) PlannedAction {
		planned.Status = status
		if err != nil {
			planned.Error = redactor.ErrorText(err)
		}
		return planned
	}
	switch action.Type {
	case ActionReply:
		text, err := x.renderTemplate(ctx, comp, ca.text, data)
		if err != nil {
			return fail("invalid", err)
		}
		planned.TargetChat = ev.Chat.ID
		planned.Summary = redactor.Redact(truncateText(text, 160))
	case ActionSend:
		text, err := x.renderTemplate(ctx, comp, ca.text, data)
		if err != nil {
			return fail("invalid", err)
		}
		chatID := ev.Chat.ID
		if ca.chatID != nil {
			rendered, err := x.renderTemplate(ctx, comp, ca.chatID, data)
			if err != nil {
				return fail("invalid", err)
			}
			chatID = strings.TrimSpace(rendered)
			if chatID == "" {
				return fail("invalid", errors.New("workflow: rendered chat_id is empty"))
			}
		}
		planned.TargetChat = chatID
		planned.Summary = redactor.Redact(truncateText(text, 160))
	case ActionCommand:
		exposed, ok := comp.exposedDefs[action.Command]
		if !ok {
			return fail("invalid", fmt.Errorf("workflow: command %q is not exposed", action.Command))
		}
		if len(exposed.Permissions) > 0 && !x.authorize(ctx, ev, exposed.Permissions...) {
			planned.Permission = strings.Join(exposed.Permissions, "|")
			return fail("denied", fmt.Errorf("workflow: command %q requires exposure permission", action.Command))
		}
		if x.cfg.Engine == nil {
			return fail("invalid", errors.New("workflow: engine is unavailable for command action"))
		}
		if _, ok := findCommandInfo(x.cfg.Engine.Commands(), action.Command); !ok {
			return fail("invalid", fmt.Errorf("workflow: exposed command %q is not registered", action.Command))
		}
		args := make([]string, 0, len(ca.args))
		for i, argTmpl := range ca.args {
			rendered, err := x.renderTemplate(ctx, comp, argTmpl, data)
			if err != nil {
				return fail("invalid", fmt.Errorf("workflow: command arg %d: %w", i, err))
			}
			args = append(args, rendered)
		}
		planned.Summary = redactor.Redact(truncateText("/"+action.Command+" "+commandDisplay(args), 160))
		planned.Detail = map[string]any{"command": action.Command, "args": len(args), "exposed": true}
	case ActionFSM:
		stateName, err := x.renderTemplate(ctx, comp, ca.state, data)
		if err != nil {
			return fail("invalid", err)
		}
		stateName = strings.TrimSpace(stateName)
		if !validStateName(stateName) {
			return fail("invalid", errors.New("workflow: rendered fsm state is invalid"))
		}
		if machineDecl, ok := comp.machines[action.Machine]; ok && !machineHasState(machineDecl, stateName) {
			return fail("invalid", fmt.Errorf("workflow: fsm state %q is not declared in machine %q", stateName, action.Machine))
		}
		planned.Summary = action.Machine + " -> " + stateName
		planned.Detail = map[string]any{"machine": action.Machine, "state": stateName, "data_keys": len(ca.data)}
	case ActionAI:
		if !x.authorize(ctx, ev, action.Permission) {
			planned.Permission = action.Permission
			return fail("denied", fmt.Errorf("workflow: AI action requires permission %q", action.Permission))
		}
		prompt, err := x.renderTemplate(ctx, comp, ca.prompt, data)
		if err != nil {
			return fail("invalid", err)
		}
		if strings.TrimSpace(prompt) == "" {
			return fail("invalid", errors.New("workflow: rendered AI prompt is empty"))
		}
		system := ""
		if ca.system != nil {
			system, err = x.renderTemplate(ctx, comp, ca.system, data)
			if err != nil {
				return fail("invalid", err)
			}
		}
		planned.Permission = action.Permission
		planned.TargetChat = ev.Chat.ID
		planned.Summary = redactor.Redact(truncateText(prompt, 120))
		planned.Detail = map[string]any{
			"prompt_sha256": digestString(prompt),
			"system_bytes":  len(system),
			"model":         action.Model,
			"reply":         ca.reply,
		}
	case ActionHTTP:
		if action.Permission != "" {
			planned.Permission = action.Permission
			if !x.authorize(ctx, ev, action.Permission) {
				return fail("denied", fmt.Errorf("workflow: http action requires permission %q", action.Permission))
			}
		}
		rawURL, err := x.renderTemplate(ctx, comp, ca.url, data)
		if err != nil {
			return fail("invalid", err)
		}
		safeURL, err := parseHTTPURL(rawURL)
		if err != nil {
			return fail("invalid", err)
		}
		bodyLen := 0
		bodyDigest := ""
		if ca.body != nil {
			rendered, err := x.renderTemplate(ctx, comp, ca.body, data)
			if err != nil {
				return fail("invalid", err)
			}
			if len(rendered) > comp.doc.Limits.MaxHTTPBodyBytes {
				return fail("limit", fmt.Errorf("workflow: http body exceeds %d bytes", comp.doc.Limits.MaxHTTPBodyBytes))
			}
			bodyLen = len(rendered)
			bodyDigest = digestString(rendered)
		}
		headers := make([]string, 0, len(ca.headers))
		hasSecret := false
		for _, header := range ca.headers {
			if header.literal {
				hasSecret = true
			} else if header.tmpl != nil {
				if _, err := x.renderTemplate(ctx, comp, header.tmpl, data); err != nil {
					return fail("invalid", fmt.Errorf("workflow: http header %s: %w", header.name, err))
				}
			}
			headers = append(headers, header.name)
		}
		planned.Summary = action.Method + " " + safeURL
		planned.Detail = map[string]any{
			"method":      action.Method,
			"url":         safeURL,
			"headers":     headers,
			"secret_refs": hasSecret,
			"body_bytes":  bodyLen,
			"body_sha256": bodyDigest,
		}
	case ActionState:
		if err := x.doStateAction(ctx, comp, ca, ev, data, true); err != nil {
			return fail(statePlanErrorStatus(err), err)
		}
		planned.Summary = action.Op + " " + action.Scope + ":" + redactor.Redact(strings.TrimSpace(action.Key))
		planned.Detail = map[string]any{"op": action.Op, "scope": action.Scope}
	case ActionEgress:
		if action.Permission != "" {
			planned.Permission = action.Permission
			if !x.authorize(ctx, ev, action.Permission) {
				return fail("denied", fmt.Errorf("workflow: egress action requires permission %q", action.Permission))
			}
		}
		text, err := x.renderTemplate(ctx, comp, ca.text, data)
		if err != nil {
			return fail("invalid", err)
		}
		chatID := ev.Chat.ID
		if ca.chatID != nil {
			rendered, err := x.renderTemplate(ctx, comp, ca.chatID, data)
			if err != nil {
				return fail("invalid", err)
			}
			chatID = strings.TrimSpace(rendered)
		}
		if chatID == "" {
			return fail("invalid", errors.New("workflow: egress chat_id is empty"))
		}
		if ca.userID != nil {
			if _, err := x.renderTemplate(ctx, comp, ca.userID, data); err != nil {
				return fail("invalid", err)
			}
		}
		planned.TargetChat = chatID
		planned.Summary = "egress " + action.Kind + " " + digestString(text)[:12]
		planned.Detail = map[string]any{"kind": action.Kind, "text_sha256": digestString(text)}
	default:
		return fail("invalid", fmt.Errorf("workflow: unsupported action type %q", action.Type))
	}
	return planned
}

func statePlanErrorStatus(err error) string {
	if errors.Is(err, state.ErrNotFound) {
		return "invalid"
	}
	return "invalid"
}

func digestString(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func trimHash(hash string, n int) string {
	if len(hash) <= n {
		return hash
	}
	return hash[:n]
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if b <= 0 || a < b {
		return a
	}
	return b
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
