package workflow

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/scheduler"
)

// ValidationError 是一条带文档路径的校验错误。
type ValidationError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// Error 实现 error。
func (e ValidationError) Error() string {
	if e.Path == "" {
		return e.Message
	}
	return e.Path + ": " + e.Message
}

// ValidationErrors 是一组校验错误；Error 按收集顺序拼接。
type ValidationErrors []ValidationError

// Error 实现 error。
func (e ValidationErrors) Error() string {
	parts := make([]string, 0, len(e))
	for _, item := range e {
		parts = append(parts, item.Error())
	}
	return strings.Join(parts, "; ")
}

// Unwrap 支持 errors.Is/As 遍历。
func (e ValidationErrors) Unwrap() []error {
	out := make([]error, len(e))
	for i, item := range e {
		out[i] = item
	}
	return out
}

type compiledDocument struct {
	doc         *Document
	rules       []*compiledRule // sorted by priority asc, id asc
	byID        map[string]*compiledRule
	exposedDefs map[string]ExposedCommand
	machines    map[string]Machine
	redactor    *Redactor
}

type compiledRule struct {
	rule       *Rule
	index      int
	order      int
	trigger    compiledTrigger
	conditions []compiledCondition
	actions    []compiledAction
}

type compiledTrigger struct {
	kind        string
	kinds       map[string]struct{}
	command     string
	prefix      string
	every       time.Duration
	after       time.Duration
	cron        *scheduler.Cron
	connector   string
	chatID      *compiledTemplate
	chatIsGroup bool
}

type compiledCondition struct {
	condition      *Condition
	values         map[string]struct{}
	ids            map[string]struct{}
	permissionsAny []string
	permissionsAll []string
	key            *compiledTemplate
	equals         *compiledTemplate
	notEquals      *compiledTemplate
	value          *compiledTemplate
	pattern        string
	regex          *regexp.Regexp
	expr           exprNode
	afterMin       int
	beforeMin      int
	window         time.Duration
}

type compiledHeader struct {
	name     string
	raw      string
	tmpl     *compiledTemplate
	segments []secretSegment
	literal  bool
}

type compiledAction struct {
	action   *Action
	text     *compiledTemplate
	chatID   *compiledTemplate
	args     []*compiledTemplate
	stateKey *compiledTemplate
	value    *compiledTemplate
	state    *compiledTemplate
	data     map[string]*compiledTemplate
	prompt   *compiledTemplate
	system   *compiledTemplate
	url      *compiledTemplate
	body     *compiledTemplate
	userID   *compiledTemplate
	headers  []compiledHeader
	timeout  time.Duration
	ttl      time.Duration
	index    int
	reply    bool
}

type parseState struct {
	prefix         string
	errs           ValidationErrors
	limits         Limits
	secrets        map[string]string
	exposed        map[string]struct{}
	exposedDefs    map[string]ExposedCommand
	machines       []Machine
	machineNames   map[string]struct{}
	machinesByName map[string]Machine
	machineValid   map[string]bool
}

func (p *parseState) path(parts ...string) string {
	out := p.prefix
	for _, part := range parts {
		if part == "" {
			continue
		}
		if strings.HasPrefix(part, "[") || out == "" {
			out += part
		} else if out == "" {
			out = part
		} else {
			if strings.HasPrefix(part, ".") {
				out += part
			} else {
				out += "." + part
			}
		}
	}
	return out
}

func (p *parseState) add(path string, format string, args ...any) {
	p.errs = append(p.errs, ValidationError{Path: path, Message: fmt.Sprintf(format, args...)})
}

func (p *parseState) addErr(path string, err error) {
	if err == nil {
		return
	}
	p.errs = append(p.errs, ValidationError{Path: path, Message: err.Error()})
}

// ParseConfig 严格校验原始配置 map 并编译规则文档。
//
// prefix 用于错误路径前缀（例如 "plugins.workflow"）；返回的错误总是
// ValidationErrors（可按路径检查）。未知字段、未知/不支持类型、越界大小与
// 非法模板都会按字段路径报告。
func ParseConfig(raw map[string]any, prefix string) (*Document, error) {
	p := &parseState{
		prefix:         prefix,
		limits:         DefaultLimits(),
		secrets:        make(map[string]string),
		exposed:        make(map[string]struct{}),
		exposedDefs:    make(map[string]ExposedCommand),
		machineNames:   make(map[string]struct{}),
		machinesByName: make(map[string]Machine),
		machineValid:   make(map[string]bool),
	}
	doc := p.parseDocument(raw)
	if len(p.errs) > 0 {
		return nil, p.errs
	}
	return doc, nil
}

// ValidateConfig 返回全部校验错误（不构建可执行文档）。
func ValidateConfig(raw map[string]any, prefix string) []ValidationError {
	p := &parseState{
		prefix:         prefix,
		limits:         DefaultLimits(),
		secrets:        make(map[string]string),
		exposed:        make(map[string]struct{}),
		exposedDefs:    make(map[string]ExposedCommand),
		machineNames:   make(map[string]struct{}),
		machinesByName: make(map[string]Machine),
		machineValid:   make(map[string]bool),
	}
	_ = p.parseDocument(raw)
	return p.errs
}

// ParseConfigBytes 解析 YAML/JSON 字节并校验；拒绝非对象根节点与未知字段。
func ParseConfigBytes(data []byte, prefix string) (*Document, error) {
	var raw any
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&raw); err != nil {
		return nil, ValidationErrors{{Path: prefix, Message: "decode workflow document: " + err.Error()}}
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, ValidationErrors{{Path: prefix, Message: fmt.Sprintf("workflow document must be a mapping, got %T", raw)}}
	}
	return ParseConfig(obj, prefix)
}

func (p *parseState) parseDocument(raw map[string]any) *Document {
	doc := &Document{
		Version:    SchemaVersion,
		Priority:   50,
		DeadLetter: true,
		Limits:     p.limits,
		Secrets:    p.secrets,
	}
	if raw == nil {
		doc.compiled = &compiledDocument{doc: doc, byID: map[string]*compiledRule{}, redactor: NewRedactor()}
		return doc
	}
	allowed := map[string]struct{}{
		"version": {}, "dry_run": {}, "priority": {}, "dead_letter": {},
		"limits": {}, "secrets": {}, "machines": {}, "exposed_commands": {},
		"rules": {}, "enabled": {},
	}
	hasContent := false
	for key := range raw {
		if _, ok := allowed[key]; !ok {
			p.add(p.path(key), "unknown field %q", key)
		}
		if key != "enabled" && key != "version" {
			hasContent = true
		}
	}
	versionRaw, hasVersion := raw["version"]
	if !hasVersion {
		if hasContent {
			p.add(p.path("version"), "version is required for workflow documents")
		}
	} else {
		version, ok := intValue(versionRaw)
		if !ok || version != SchemaVersion {
			p.add(p.path("version"), "unsupported workflow version %v (want %d)", versionRaw, SchemaVersion)
		} else {
			doc.Version = version
		}
	}
	if v, ok := boolValue(raw["dry_run"]); ok {
		doc.DryRun = v
	} else if raw["dry_run"] != nil {
		p.add(p.path("dry_run"), "dry_run must be a boolean")
	}
	if v, ok := intValue(raw["priority"]); ok {
		if v < -1000 || v > 1000 {
			p.add(p.path("priority"), "priority must be between -1000 and 1000")
		} else {
			doc.Priority = v
		}
	} else if raw["priority"] != nil {
		p.add(p.path("priority"), "priority must be an integer")
	}
	if v, ok := boolValue(raw["dead_letter"]); ok {
		doc.DeadLetter = v
	} else if raw["dead_letter"] != nil {
		p.add(p.path("dead_letter"), "dead_letter must be a boolean")
	}
	if rawLimits, ok := raw["limits"]; ok && rawLimits != nil {
		p.parseLimits(rawLimits, &doc.Limits)
		p.limits = doc.Limits
	}
	doc.Limits = p.limits
	if rawSecrets, ok := raw["secrets"]; ok && rawSecrets != nil {
		p.parseSecrets(rawSecrets)
		doc.Secrets = p.secrets
	}
	p.parseMachines(raw["machines"])
	doc.Machines = p.machines
	p.parseExposedCommands(raw["exposed_commands"])
	if len(p.exposedDefs) > 0 {
		names := make([]string, 0, len(p.exposedDefs))
		for name := range p.exposedDefs {
			names = append(names, name)
		}
		sort.Strings(names)
		doc.ExposedCommands = make([]ExposedCommand, 0, len(names))
		for _, name := range names {
			doc.ExposedCommands = append(doc.ExposedCommands, p.exposedDefs[name])
		}
	}

	// 文档大小按规范化 JSON 字节计量；在规则展开前执行。
	if encoded, err := jsonx.Marshal(raw); err != nil {
		p.addErr(p.path(), fmt.Errorf("encode document for size check: %w", err))
	} else if len(encoded) > p.limits.MaxDocumentBytes {
		p.add(p.path(), "document size %d bytes exceeds limit %d", len(encoded), p.limits.MaxDocumentBytes)
	}

	var rules []Rule
	if rawRules, ok := raw["rules"]; ok && rawRules != nil {
		list, ok := rawRules.([]any)
		if !ok {
			p.add(p.path("rules"), "rules must be a list, got %T", rawRules)
		} else if len(list) > p.limits.MaxRules {
			p.add(p.path("rules"), "rules count %d exceeds limit %d", len(list), p.limits.MaxRules)
		} else {
			rules = make([]Rule, 0, len(list))
			seenIDs := make(map[string]int, len(list))
			for i, item := range list {
				rule, ok := p.parseRule(i, item)
				if ok {
					if rule.ID != "" {
						if prev, dup := seenIDs[rule.ID]; dup {
							p.add(p.path("rules", fmt.Sprintf("[%d].id", i)), "duplicate rule id %q (first defined at rules[%d])", rule.ID, prev)
						} else {
							seenIDs[rule.ID] = i
						}
					}
					rules = append(rules, rule)
				}
			}
		}
	}
	doc.Rules = rules
	if len(p.errs) > 0 {
		return nil
	}
	compiled := p.compileDocument(doc)
	return compiled.doc
}

func (p *parseState) parseLimits(raw any, limits *Limits) {
	obj, ok := raw.(map[string]any)
	if !ok {
		p.add(p.path("limits"), "limits must be a mapping, got %T", raw)
		return
	}
	allowed := map[string]struct{}{
		"max_document_bytes": {}, "max_rule_bytes": {}, "max_action_bytes": {},
		"max_rules": {}, "max_conditions_per_rule": {}, "max_actions_per_rule": {},
		"max_actions_per_event": {}, "max_concurrency": {}, "max_depth": {}, "rule_timeout": {},
		"max_template_bytes": {}, "max_output_bytes": {}, "max_expression_steps": {},
		"max_http_body_bytes": {}, "max_rate_keys": {}, "dedup_ttl": {},
		"dead_letter_limit": {},
	}
	for key := range obj {
		if _, ok := allowed[key]; !ok {
			p.add(p.path("limits", key), "unknown field %q", key)
		}
	}
	readInt := func(key string, min, max int, assign func(int)) {
		rawVal, exists := obj[key]
		if !exists || rawVal == nil {
			return
		}
		value, ok := intValue(rawVal)
		if !ok {
			p.add(p.path("limits", key), "must be an integer")
			return
		}
		if value < min || value > max {
			p.add(p.path("limits", key), "must be between %d and %d, got %d", min, max, value)
			return
		}
		assign(value)
	}
	readDuration := func(key string, min, max time.Duration, assign func(time.Duration)) {
		rawVal, exists := obj[key]
		if !exists || rawVal == nil {
			return
		}
		value, err := durationValue(rawVal)
		if err != nil {
			p.addErr(p.path("limits", key), err)
			return
		}
		if value < min || value > max {
			p.add(p.path("limits", key), "must be between %s and %s, got %s", min, max, value)
			return
		}
		assign(value)
	}
	readInt("max_document_bytes", 512, HardMaxDocumentBytes, func(v int) { limits.MaxDocumentBytes = v })
	readInt("max_rule_bytes", 256, HardMaxRuleBytes, func(v int) { limits.MaxRuleBytes = v })
	readInt("max_action_bytes", 128, HardMaxActionBytes, func(v int) { limits.MaxActionBytes = v })
	readInt("max_rules", 1, HardMaxRules, func(v int) { limits.MaxRules = v })
	readInt("max_conditions_per_rule", 1, HardMaxConditionsPerRule, func(v int) { limits.MaxConditionsPerRule = v })
	readInt("max_actions_per_rule", 1, HardMaxActionsPerRule, func(v int) { limits.MaxActionsPerRule = v })
	readInt("max_actions_per_event", 1, HardMaxActionsPerEvent, func(v int) { limits.MaxActionsPerEvent = v })
	readInt("max_concurrency", 1, HardMaxConcurrency, func(v int) { limits.MaxConcurrency = v })
	readInt("max_depth", 1, 16, func(v int) { limits.MaxDepth = v })
	readDuration("rule_timeout", 10*time.Millisecond, HardMaxRuleTimeout, func(v time.Duration) { limits.RuleTimeout = v })
	readInt("max_template_bytes", 64, HardMaxTemplateBytes, func(v int) { limits.MaxTemplateBytes = v })
	readInt("max_output_bytes", 64, HardMaxOutputBytes, func(v int) { limits.MaxOutputBytes = v })
	readInt("max_expression_steps", 1, HardMaxExpressionSteps, func(v int) { limits.MaxExpressionSteps = v })
	readInt("max_http_body_bytes", 128, HardMaxHTTPBodyBytes, func(v int) { limits.MaxHTTPBodyBytes = v })
	readInt("max_rate_keys", 1, 65536, func(v int) { limits.MaxRateKeys = v })
	readDuration("dedup_ttl", time.Second, 30*24*time.Hour, func(v time.Duration) { limits.DedupTTL = v })
	readInt("dead_letter_limit", 1, 1024, func(v int) { limits.DeadLetterLimit = v })
}

func (p *parseState) parseSecrets(raw any) {
	obj, ok := raw.(map[string]any)
	if !ok {
		p.add(p.path("secrets"), "secrets must be a mapping of name to value, got %T", raw)
		return
	}
	if len(obj) > HardMaxSecrets {
		p.add(p.path("secrets"), "too many secrets (%d, max %d)", len(obj), HardMaxSecrets)
		return
	}
	for name, value := range obj {
		path := p.path("secrets", name)
		if !validSecretName(name) {
			p.add(path, "invalid secret name %q", name)
			continue
		}
		str, ok := value.(string)
		if !ok {
			p.add(path, "secret value must be a string")
			continue
		}
		if strings.TrimSpace(str) == "" {
			p.add(path, "secret value must not be empty")
			continue
		}
		if len(str) > 64<<10 {
			p.add(path, "secret value exceeds 64 KiB")
			continue
		}
		p.secrets[name] = str
	}
}

func (p *parseState) parseMachines(raw any) {
	if raw == nil {
		return
	}
	list, ok := raw.([]any)
	if !ok {
		p.add(p.path("machines"), "machines must be a list, got %T", raw)
		return
	}
	if len(list) > HardMaxMachines {
		p.add(p.path("machines"), "too many machines (%d, max %d)", len(list), HardMaxMachines)
		return
	}
	for i, item := range list {
		base := p.path("machines", fmt.Sprintf("[%d]", i))
		obj, ok := item.(map[string]any)
		if !ok {
			p.add(base, "machine must be a mapping")
			continue
		}
		checkFields(p, base, obj, "name", "initial", "states", "transitions")
		name, ok := stringValue(obj["name"])
		if !ok || !validIdentifier(name) {
			p.add(base+".name", "valid machine name is required")
			continue
		}
		if _, dup := p.machineNames[name]; dup {
			p.add(base+".name", "duplicate machine name %q", name)
			continue
		}
		p.machineNames[name] = struct{}{}
		complete := true

		initial := ""
		if rawInitial, exists := obj["initial"]; !exists || rawInitial == nil {
			p.add(base+".initial", "initial state is required")
			complete = false
		} else if value, ok := rawInitial.(string); !ok {
			p.add(base+".initial", "initial must be a string")
			complete = false
		} else if value = strings.TrimSpace(value); !validStateName(value) {
			p.add(base+".initial", "initial must be a valid state name")
			complete = false
		} else {
			initial = value
		}

		var states []string
		statesSet := make(map[string]struct{})
		if rawStates, exists := obj["states"]; !exists || rawStates == nil {
			p.add(base+".states", "states are required")
			complete = false
		} else {
			values, err := stringList(rawStates)
			if err != nil {
				p.addErr(base+".states", err)
				complete = false
			} else if len(values) == 0 {
				p.add(base+".states", "states must contain at least one state")
				complete = false
			} else if len(values) > 64 {
				p.add(base+".states", "too many states (%d, max 64)", len(values))
				complete = false
			} else {
				for j, state := range values {
					if !validStateName(state) {
						p.add(base+fmt.Sprintf(".states[%d]", j), "invalid state name %q", state)
						complete = false
						continue
					}
					if _, dup := statesSet[state]; dup {
						p.add(base+fmt.Sprintf(".states[%d]", j), "duplicate state %q", state)
						complete = false
						continue
					}
					statesSet[state] = struct{}{}
					states = append(states, state)
				}
			}
		}
		if initial != "" && len(statesSet) > 0 {
			if _, hasInitial := statesSet[initial]; !hasInitial {
				p.add(base+".initial", "initial state %q is not declared in states", initial)
				complete = false
			}
		}

		var transitions []MachineTransition
		if rawTransitions, exists := obj["transitions"]; exists && rawTransitions != nil {
			list, ok := rawTransitions.([]any)
			if !ok {
				p.add(base+".transitions", "transitions must be a list, got %T", rawTransitions)
				complete = false
			} else if len(list) > HardMaxMachineTransitions {
				p.add(base+".transitions", "too many transitions (%d, max %d)", len(list), HardMaxMachineTransitions)
				complete = false
			} else {
				for j, item := range list {
					tbase := base + fmt.Sprintf(".transitions[%d]", j)
					tobj, ok := item.(map[string]any)
					if !ok {
						p.add(tbase, "transition must be a mapping")
						complete = false
						continue
					}
					checkFields(p, tbase, tobj, "from", "to", "event")
					from, fromOK := stringValue(tobj["from"])
					if !fromOK || (from != "*" && !validStateName(from)) {
						p.add(tbase+".from", "from must be a valid state name or *")
						complete = false
						from = ""
					} else if from != "*" && len(statesSet) > 0 {
						if _, ok := statesSet[from]; !ok {
							p.add(tbase+".from", "state %q is not declared in states", from)
							complete = false
							from = ""
						}
					}
					to, toOK := stringValue(tobj["to"])
					if !toOK || !validStateName(to) {
						p.add(tbase+".to", "to must be a valid state name")
						complete = false
						to = ""
					} else if len(statesSet) > 0 {
						if _, ok := statesSet[to]; !ok {
							p.add(tbase+".to", "state %q is not declared in states", to)
							complete = false
							to = ""
						}
					}
					event := ""
					if rawEvent, exists := tobj["event"]; exists && rawEvent != nil {
						value, ok := rawEvent.(string)
						trimmed := strings.TrimSpace(value)
						if !ok || trimmed == "" || len(value) > 128 || strings.ContainsAny(value, "\r\n\x00") {
							p.add(tbase+".event", "event must be a non-empty safe string (max 128 bytes)")
							complete = false
						} else {
							event = trimmed
						}
					}
					if from != "" && to != "" {
						transitions = append(transitions, MachineTransition{From: from, To: to, Event: event})
					}
				}
			}
		}

		machine := Machine{Name: name, Initial: initial, States: states, Transitions: transitions}
		p.machines = append(p.machines, machine)
		p.machinesByName[name] = machine
		p.machineValid[name] = complete
	}
}

func (p *parseState) parseExposedCommands(raw any) {
	if raw == nil {
		return
	}
	list, ok := raw.([]any)
	if !ok {
		p.add(p.path("exposed_commands"), "exposed_commands must be a list, got %T", raw)
		return
	}
	if len(list) > HardMaxExposedCommands {
		p.add(p.path("exposed_commands"), "too many exposed commands (%d, max %d)", len(list), HardMaxExposedCommands)
		return
	}
	for i, item := range list {
		base := p.path("exposed_commands", fmt.Sprintf("[%d]", i))
		obj, ok := item.(map[string]any)
		if !ok {
			p.add(base, "exposed command must be a mapping")
			continue
		}
		checkFields(p, base, obj, "name", "permissions", "description")
		name, ok := stringValue(obj["name"])
		if !ok || !validCommandName(name) {
			p.add(base+".name", "valid command name is required")
			continue
		}
		if _, dup := p.exposed[name]; dup {
			p.add(base+".name", "duplicate exposed command %q", name)
			continue
		}
		perms, err := permissionList(obj["permissions"])
		if err != nil {
			p.addErr(base+".permissions", err)
			continue
		}
		description := ""
		if rawDesc, exists := obj["description"]; exists && rawDesc != nil {
			value, ok := rawDesc.(string)
			if !ok {
				p.add(base+".description", "description must be a string")
				continue
			}
			if len([]rune(value)) > 256 {
				p.add(base+".description", "description exceeds 256 characters")
				continue
			}
			description = strings.TrimSpace(value)
		}
		p.exposed[name] = struct{}{}
		p.exposedDefs[name] = ExposedCommand{Name: name, Permissions: perms, Description: description}
	}
}

func (p *parseState) parseRule(index int, raw any) (Rule, bool) {
	base := p.path("rules", fmt.Sprintf("[%d]", index))
	obj, ok := raw.(map[string]any)
	if !ok {
		p.add(base, "rule must be a mapping, got %T", raw)
		return Rule{}, false
	}
	if encoded, err := jsonx.Marshal(obj); err == nil && len(encoded) > p.limits.MaxRuleBytes {
		p.add(base, "rule size %d bytes exceeds limit %d", len(encoded), p.limits.MaxRuleBytes)
		return Rule{}, false
	}
	checkFields(p, base, obj, "id", "description", "priority", "enabled", "trigger", "conditions", "condition_mode", "actions")
	rule := Rule{Enabled: true, Priority: 100, ConditionMode: ConditionModeAll}
	if id, ok := stringValue(obj["id"]); ok && validRuleID(id) {
		rule.ID = id
	} else {
		p.add(base+".id", "valid rule id is required (max 64 chars: letters, digits, _, ., -, :)")
	}
	if desc, exists := obj["description"]; exists && desc != nil {
		if value, ok := desc.(string); ok {
			if len([]rune(value)) > 512 {
				p.add(base+".description", "description exceeds 512 characters")
			} else {
				rule.Description = strings.TrimSpace(value)
			}
		} else {
			p.add(base+".description", "description must be a string")
		}
	}
	if rawPriority, exists := obj["priority"]; exists && rawPriority != nil {
		if value, ok := intValue(rawPriority); ok {
			if value < -1000 || value > 1000 {
				p.add(base+".priority", "priority must be between -1000 and 1000")
			} else {
				rule.Priority = value
			}
		} else {
			p.add(base+".priority", "priority must be an integer")
		}
	}
	if rawEnabled, exists := obj["enabled"]; exists && rawEnabled != nil {
		if value, ok := boolValue(rawEnabled); ok {
			rule.Enabled = value
		} else {
			p.add(base+".enabled", "enabled must be a boolean")
		}
	}
	if rawMode, exists := obj["condition_mode"]; exists && rawMode != nil {
		value, ok := stringValue(rawMode)
		if !ok || (value != ConditionModeAll && value != ConditionModeAny) {
			p.add(base+".condition_mode", "condition_mode must be all or any")
		} else {
			rule.ConditionMode = value
		}
	}
	if rawTrigger, exists := obj["trigger"]; exists && rawTrigger != nil {
		rule.Trigger = p.parseTrigger(base+".trigger", rawTrigger)
	} else {
		p.add(base+".trigger", "trigger is required")
	}
	if rawConditions, exists := obj["conditions"]; exists && rawConditions != nil {
		list, ok := rawConditions.([]any)
		if !ok {
			p.add(base+".conditions", "conditions must be a list, got %T", rawConditions)
		} else if len(list) > p.limits.MaxConditionsPerRule {
			p.add(base+".conditions", "conditions count %d exceeds limit %d", len(list), p.limits.MaxConditionsPerRule)
		} else {
			rule.Conditions = make([]Condition, 0, len(list))
			for i, item := range list {
				cond, ok := p.parseCondition(base+fmt.Sprintf(".conditions[%d]", i), item)
				if ok {
					rule.Conditions = append(rule.Conditions, cond)
				}
			}
		}
	}
	if rawActions, exists := obj["actions"]; exists && rawActions != nil {
		list, ok := rawActions.([]any)
		if !ok {
			p.add(base+".actions", "actions must be a list, got %T", rawActions)
		} else if len(list) == 0 {
			p.add(base+".actions", "at least one action is required")
		} else if len(list) > p.limits.MaxActionsPerRule {
			p.add(base+".actions", "actions count %d exceeds limit %d", len(list), p.limits.MaxActionsPerRule)
		} else {
			rule.Actions = make([]Action, 0, len(list))
			for i, item := range list {
				action, ok := p.parseAction(base+fmt.Sprintf(".actions[%d]", i), item)
				if ok {
					rule.Actions = append(rule.Actions, action)
				}
			}
		}
	} else {
		p.add(base+".actions", "actions are required")
	}
	return rule, true
}

func (p *parseState) parseTrigger(path string, raw any) Trigger {
	obj, ok := raw.(map[string]any)
	if !ok {
		p.add(path, "trigger must be a mapping, got %T", raw)
		return Trigger{}
	}
	triggerType, ok := stringValue(obj["type"])
	if !ok || triggerType == "" {
		p.add(path+".type", "trigger type is required")
		return Trigger{}
	}
	trigger := Trigger{Type: triggerType}
	switch triggerType {
	case TriggerEvent:
		checkFields(p, path, obj, "type", "kinds")
		kinds, err := requiredEventKinds(obj["kinds"])
		if err != nil {
			p.addErr(path+".kinds", err)
		}
		trigger.Kinds = kinds
	case TriggerCommand:
		checkFields(p, path, obj, "type", "name", "kinds", "prefix")
		name, ok := stringValue(obj["name"])
		if !ok || !validCommandName(name) {
			p.add(path+".name", "valid command name is required")
		}
		trigger.Command = name
		prefix := "/"
		if rawPrefix, exists := obj["prefix"]; exists && rawPrefix != nil {
			value, ok := rawPrefix.(string)
			if !ok || value == "" || len(value) > 8 || strings.ContainsAny(value, " \t\r\n\x00") {
				p.add(path+".prefix", "prefix must be a non-empty string without whitespace (max 8 bytes)")
			} else {
				prefix = value
			}
		}
		trigger.Prefix = prefix
		if rawKinds, exists := obj["kinds"]; exists && rawKinds != nil {
			kinds, err := eventKindList(rawKinds)
			if err != nil {
				p.addErr(path+".kinds", err)
			}
			trigger.Kinds = kinds
		} else {
			trigger.Kinds = []string{"group_message", "private_message", "guild_message"}
		}
	case TriggerTimer:
		checkFields(p, path, obj, "type", "every", "after", "cron", "chat_id", "chat_is_group")
		set := 0
		if rawEvery, exists := obj["every"]; exists && rawEvery != nil {
			set++
			value, err := durationValue(rawEvery)
			if err != nil || value <= 0 || value > HardMaxTimerInterval {
				p.add(path+".every", "every must be a positive duration <= %s", HardMaxTimerInterval)
			} else {
				trigger.Every = value.String()
			}
		}
		if rawAfter, exists := obj["after"]; exists && rawAfter != nil {
			set++
			value, err := durationValue(rawAfter)
			if err != nil || value <= 0 || value > HardMaxTimerInterval {
				p.add(path+".after", "after must be a positive duration <= %s", HardMaxTimerInterval)
			} else {
				trigger.After = value.String()
			}
		}
		if rawCron, exists := obj["cron"]; exists && rawCron != nil {
			set++
			value, ok := rawCron.(string)
			if !ok || strings.TrimSpace(value) == "" {
				p.add(path+".cron", "cron must be a 5-field cron string")
			} else if _, err := scheduler.ParseCron(value); err != nil {
				p.add(path+".cron", "invalid cron expression: %v", err)
			} else {
				trigger.Cron = strings.TrimSpace(value)
			}
		}
		if set != 1 {
			p.add(path, "timer trigger requires exactly one of every, after, or cron")
		}
		if rawChat, exists := obj["chat_id"]; exists && rawChat != nil {
			value, ok := rawChat.(string)
			if !ok {
				p.add(path+".chat_id", "chat_id must be a string template")
			} else if _, err := compileTemplate(value, p.limits.MaxTemplateBytes); err != nil {
				p.addErr(path+".chat_id", err)
			} else {
				trigger.ChatID = value
				trigger.chatIDSet = true
			}
		}
		if rawGroup, exists := obj["chat_is_group"]; exists && rawGroup != nil {
			value, ok := rawGroup.(bool)
			if !ok {
				p.add(path+".chat_is_group", "chat_is_group must be a boolean")
			} else {
				trigger.ChatIsGroup = value
			}
		}
	case TriggerConnector:
		checkFields(p, path, obj, "type", "name", "kinds")
		name, ok := stringValue(obj["name"])
		if !ok || !validConnectorName(name) {
			p.add(path+".name", "valid connector name is required")
		} else {
			trigger.Connector = name
		}
		if rawKinds, exists := obj["kinds"]; exists && rawKinds != nil {
			kinds, err := eventKindList(rawKinds)
			if err != nil {
				p.addErr(path+".kinds", err)
			}
			trigger.Kinds = kinds
		}
	default:
		p.add(path+".type", "unsupported trigger type %q (want event|command|timer|connector)", triggerType)
	}
	return trigger
}

func (p *parseState) parseCondition(path string, raw any) (Condition, bool) {
	obj, ok := raw.(map[string]any)
	if !ok {
		p.add(path, "condition must be a mapping, got %T", raw)
		return Condition{}, false
	}
	condType, ok := stringValue(obj["type"])
	if !ok || condType == "" {
		p.add(path+".type", "condition type is required")
		return Condition{}, false
	}
	cond := Condition{Type: condType}
	if negate, exists := obj["negate"]; exists && negate != nil {
		value, ok := negate.(bool)
		if !ok {
			p.add(path+".negate", "negate must be a boolean")
		} else {
			cond.Negate = value
		}
	}
	switch condType {
	case ConditionPlatform:
		checkFields(p, path, obj, "type", "negate", "values")
		values, err := requiredStringList(obj["values"], "values")
		if err != nil {
			p.addErr(path+".values", err)
		}
		cond.Values = values
	case ConditionChat:
		checkFields(p, path, obj, "type", "negate", "ids", "is_group", "is_dm")
		if rawIDs, exists := obj["ids"]; exists && rawIDs != nil {
			ids, err := stringList(rawIDs)
			if err != nil {
				p.addErr(path+".ids", err)
			}
			cond.IDs = ids
		}
		readBoolPtr(p, path+".is_group", obj["is_group"], &cond.IsGroup)
		readBoolPtr(p, path+".is_dm", obj["is_dm"], &cond.IsDM)
		if len(cond.IDs) == 0 && cond.IsGroup == nil && cond.IsDM == nil {
			p.add(path, "chat condition requires ids, is_group, or is_dm")
		}
	case ConditionUser:
		checkFields(p, path, obj, "type", "negate", "ids")
		ids, err := requiredStringList(obj["ids"], "ids")
		if err != nil {
			p.addErr(path+".ids", err)
		}
		cond.IDs = ids
	case ConditionRole:
		checkFields(p, path, obj, "type", "negate", "values")
		values, err := requiredStringList(obj["values"], "values")
		if err != nil {
			p.addErr(path+".values", err)
		}
		for i, value := range values {
			switch value {
			case "unknown", "member", "admin", "owner":
			default:
				p.add(path+fmt.Sprintf(".values[%d]", i), "unsupported role %q (want unknown|member|admin|owner)", value)
			}
		}
		cond.Values = values
	case ConditionPermission:
		checkFields(p, path, obj, "type", "negate", "any_of", "all_of")
		anyOf, err := permissionList(obj["any_of"])
		if err != nil {
			p.addErr(path+".any_of", err)
		}
		allOf, err := permissionList(obj["all_of"])
		if err != nil {
			p.addErr(path+".all_of", err)
		}
		if len(anyOf) == 0 && len(allOf) == 0 {
			p.add(path, "permission condition requires any_of or all_of")
		}
		cond.AnyOf = anyOf
		cond.AllOf = allOf
	case ConditionState:
		checkFields(p, path, obj, "type", "negate", "key", "scope", "exists", "equals", "not_equals")
		if key, ok := stringValue(obj["key"]); !ok || key == "" {
			p.add(path+".key", "state condition key is required")
		} else if _, err := compileTemplate(key, p.limits.MaxTemplateBytes); err != nil {
			p.addErr(path+".key", err)
		} else {
			cond.Key = key
		}
		scope := "chat"
		if rawScope, exists := obj["scope"]; exists && rawScope != nil {
			value, ok := stringValue(rawScope)
			if !ok || (value != "chat" && value != "account") {
				p.add(path+".scope", "scope must be chat or account")
			} else {
				scope = value
			}
		}
		cond.Scope = scope
		readBoolPtr(p, path+".exists", obj["exists"], &cond.Exists)
		hasEquals := false
		hasNotEquals := false
		for _, field := range []string{"equals", "not_equals"} {
			if rawValue, exists := obj[field]; exists && rawValue != nil {
				// 显式出现即视为存在，即使值为空字符串（#567）。
				if field == "equals" {
					hasEquals = true
				} else {
					hasNotEquals = true
				}
				value, ok := rawValue.(string)
				if !ok {
					p.add(path+"."+field, "%s must be a template string", field)
					continue
				}
				if _, err := compileTemplate(value, p.limits.MaxTemplateBytes); err != nil {
					p.addErr(path+"."+field, err)
					continue
				}
				if field == "equals" {
					cond.Equals = value
					cond.equalsSet = true
				} else {
					cond.NotEquals = value
					cond.notEqualsSet = true
				}
			}
		}
		if hasEquals && hasNotEquals {
			p.add(path, "equals and not_equals are mutually exclusive")
		}
		if cond.Exists == nil && !hasEquals && !hasNotEquals {
			p.add(path, "state condition requires exists, equals, or not_equals")
		}
	case ConditionTime:
		checkFields(p, path, obj, "type", "negate", "after", "before")
		if cond.After, _ = parseClockField(p, path+".after", obj["after"], "after"); cond.After != "" {
			if _, ok := parseClockMinutes(cond.After); !ok {
				p.add(path+".after", "after must be HH:MM (UTC)")
			}
		}
		if cond.Before, _ = parseClockField(p, path+".before", obj["before"], "before"); cond.Before != "" {
			if _, ok := parseClockMinutes(cond.Before); !ok {
				p.add(path+".before", "before must be HH:MM (UTC)")
			}
		}
		if cond.After == "" && cond.Before == "" {
			p.add(path, "time condition requires after or before")
		}
	case ConditionRate:
		checkFields(p, path, obj, "type", "negate", "limit", "window", "rate_key")
		if limit, ok := intValue(obj["limit"]); !ok || limit < 1 || limit > 100000 {
			p.add(path+".limit", "limit must be an integer between 1 and 100000")
		} else {
			cond.Limit = limit
		}
		if window, err := durationValue(obj["window"]); err != nil {
			p.addErr(path+".window", err)
		} else if window < 10*time.Millisecond || window > 24*time.Hour {
			p.add(path+".window", "window must be between 10ms and 24h")
		} else {
			cond.Window = window.String()
		}
		cond.RateKey = "chat_user"
		if rawKey, exists := obj["rate_key"]; exists && rawKey != nil {
			value, ok := stringValue(rawKey)
			switch value {
			case "rule", "chat", "user", "chat_user", "account":
				if ok {
					cond.RateKey = value
				}
			default:
				p.add(path+".rate_key", "rate_key must be rule|chat|user|chat_user|account")
			}
		}
	case ConditionText:
		checkFields(p, path, obj, "type", "negate", "op", "value", "pattern", "case_sensitive")
		op, ok := stringValue(obj["op"])
		switch op {
		case "equals", "not_equals", "contains", "not_contains", "prefix", "suffix", "regex":
			if ok {
				cond.Op = op
			}
		default:
			p.add(path+".op", "unsupported text op %q", op)
		}
		if pattern, ok := stringValue(obj["pattern"]); !ok || pattern == "" {
			p.add(path+".pattern", "pattern is required")
		} else if len(pattern) > p.limits.MaxTemplateBytes {
			p.add(path+".pattern", "pattern exceeds %d bytes", p.limits.MaxTemplateBytes)
		} else {
			if op == "regex" {
				expr := pattern
				if cs, ok := boolValue(obj["case_sensitive"]); ok && !cs {
					expr = "(?i)" + expr
				} else if rawCS, exists := obj["case_sensitive"]; exists && rawCS != nil {
					if _, ok := rawCS.(bool); !ok {
						p.add(path+".case_sensitive", "case_sensitive must be a boolean")
					}
				}
				if _, err := regexp.Compile(expr); err != nil {
					p.addErr(path+".pattern", fmt.Errorf("invalid regex: %w", err))
				}
			}
			cond.Pattern = pattern
		}
		if rawValue, exists := obj["value"]; exists && rawValue != nil {
			value, ok := rawValue.(string)
			if !ok {
				p.add(path+".value", "value must be a template string")
			} else if _, err := compileTemplate(value, p.limits.MaxTemplateBytes); err != nil {
				p.addErr(path+".value", err)
			} else {
				cond.Value = value
				// 显式 value（含空字符串）必须保留并编译为空模板；只有省略/null
				// 才回落默认事件正文（#690）。
				cond.valueSet = true
			}
		}
		if rawCS, exists := obj["case_sensitive"]; exists && rawCS != nil {
			value, ok := rawCS.(bool)
			if !ok {
				p.add(path+".case_sensitive", "case_sensitive must be a boolean")
			} else {
				cond.CaseSensitive = &value
			}
		}
	case ConditionExpression:
		checkFields(p, path, obj, "type", "negate", "expr")
		expr, ok := stringValue(obj["expr"])
		if !ok || expr == "" {
			p.add(path+".expr", "expr is required")
		} else if len(expr) > p.limits.MaxTemplateBytes {
			p.add(path+".expr", "expr exceeds %d bytes", p.limits.MaxTemplateBytes)
		} else if _, err := parseExpression(expr); err != nil {
			p.addErr(path+".expr", err)
		} else {
			cond.Expr = expr
		}
	default:
		p.add(path+".type", "unsupported condition type %q", condType)
	}
	return cond, true
}

func (p *parseState) parseAction(path string, raw any) (Action, bool) {
	obj, ok := raw.(map[string]any)
	if !ok {
		p.add(path, "action must be a mapping, got %T", raw)
		return Action{}, false
	}
	if encoded, err := jsonx.Marshal(obj); err == nil && len(encoded) > p.limits.MaxActionBytes {
		p.add(path, "action size %d bytes exceeds limit %d", len(encoded), p.limits.MaxActionBytes)
		return Action{}, false
	}
	actionType, ok := stringValue(obj["type"])
	if !ok || actionType == "" {
		p.add(path+".type", "action type is required")
		return Action{}, false
	}
	action := Action{Type: actionType, OnError: OnErrorContinue}
	if rawOnError, exists := obj["on_error"]; exists && rawOnError != nil {
		value, ok := stringValue(rawOnError)
		if !ok || (value != OnErrorContinue && value != OnErrorStop) {
			p.add(path+".on_error", "on_error must be continue or stop")
		} else {
			action.OnError = value
		}
	}
	compile := func(field, value string) bool {
		if _, err := compileTemplate(value, p.limits.MaxTemplateBytes); err != nil {
			p.addErr(path+"."+field, err)
			return false
		}
		return true
	}
	switch actionType {
	case ActionReply:
		checkFields(p, path, obj, "type", "on_error", "text", "markdown")
		text, ok := stringValue(obj["text"])
		if !ok || text == "" {
			p.add(path+".text", "reply text template is required")
		} else if compile("text", text) {
			action.Text = text
		}
		if value, ok := boolValue(obj["markdown"]); ok {
			action.Markdown = value
		} else if obj["markdown"] != nil {
			p.add(path+".markdown", "markdown must be a boolean")
		}
	case ActionSend:
		checkFields(p, path, obj, "type", "on_error", "text", "chat_id", "markdown")
		text, ok := stringValue(obj["text"])
		if !ok || text == "" {
			p.add(path+".text", "send text template is required")
		} else if compile("text", text) {
			action.Text = text
		}
		if rawChat, exists := obj["chat_id"]; exists && rawChat != nil {
			value, ok := rawChat.(string)
			if !ok || value == "" {
				p.add(path+".chat_id", "chat_id must be a non-empty template string")
			} else if compile("chat_id", value) {
				action.ChatID = value
				action.chatIDSet = true
			}
		}
		if value, ok := boolValue(obj["markdown"]); ok {
			action.Markdown = value
		} else if obj["markdown"] != nil {
			p.add(path+".markdown", "markdown must be a boolean")
		}
	case ActionCommand:
		checkFields(p, path, obj, "type", "on_error", "command", "args")
		name, ok := stringValue(obj["command"])
		if !ok || !validCommandName(name) {
			p.add(path+".command", "valid command name is required")
		} else {
			if _, exposed := p.exposed[name]; !exposed {
				p.add(path+".command", "command %q is not explicitly exposed in exposed_commands", name)
			}
			action.Command = name
		}
		if rawArgs, exists := obj["args"]; exists && rawArgs != nil {
			// #611：command 参数保留原始字符串（含空串/前后空白），不做 TrimSpace，
			// 由执行器在合成命令文本时逐个转义并作为精确的位置参数传递。
			args, err := commandArgList(rawArgs)
			if err != nil {
				p.addErr(path+".args", err)
			} else if len(args) > HardMaxArgs {
				p.add(path+".args", "args count %d exceeds limit %d", len(args), HardMaxArgs)
			} else {
				for i, arg := range args {
					if !compile(fmt.Sprintf("args[%d]", i), arg) {
						continue
					}
					action.Args = append(action.Args, arg)
				}
				if len(args) != len(action.Args) {
					action.Args = nil
				}
			}
		}
	case ActionFSM:
		checkFields(p, path, obj, "type", "on_error", "machine", "state", "data")
		machine, ok := stringValue(obj["machine"])
		if !ok || !validIdentifier(machine) {
			p.add(path+".machine", "valid machine name is required")
		} else {
			action.Machine = machine
		}
		state, ok := stringValue(obj["state"])
		if !ok || state == "" {
			p.add(path+".state", "state template is required")
		} else if compile("state", state) {
			action.State = state
		}
		if rawData, exists := obj["data"]; exists && rawData != nil {
			data, err := stringMap(rawData)
			if err != nil {
				p.addErr(path+".data", err)
			} else if len(data) > 16 {
				p.add(path+".data", "data has too many keys (%d, max 16)", len(data))
			} else {
				for key, value := range data {
					if !validIdentifier(key) {
						p.add(path+".data."+key, "invalid data key %q", key)
						continue
					}
					if compile("data."+key, value) {
						action.Data = setStringMap(action.Data, key, value)
					}
				}
			}
		}
		if action.Machine != "" {
			p.validateFSMAction(path, action.Machine, action.State)
		}
	case ActionAI:
		checkFields(p, path, obj, "type", "on_error", "prompt", "system", "model", "max_tokens", "permission", "reply")
		prompt, ok := stringValue(obj["prompt"])
		if !ok || prompt == "" {
			p.add(path+".prompt", "prompt template is required")
		} else if compile("prompt", prompt) {
			action.Prompt = prompt
		}
		if rawSystem, exists := obj["system"]; exists && rawSystem != nil {
			value, ok := rawSystem.(string)
			if !ok {
				p.add(path+".system", "system must be a template string")
			} else if compile("system", value) {
				action.System = value
				action.systemSet = true
			}
		}
		if rawModel, exists := obj["model"]; exists && rawModel != nil {
			value, ok := rawModel.(string)
			if !ok || len(value) > 128 || strings.ContainsAny(value, "\r\n\x00") {
				p.add(path+".model", "model must be a safe string (max 128 bytes)")
			} else {
				action.Model = strings.TrimSpace(value)
			}
		}
		if rawTokens, exists := obj["max_tokens"]; exists && rawTokens != nil {
			value, ok := intValue(rawTokens)
			if !ok || value < 0 || value > 32768 {
				p.add(path+".max_tokens", "max_tokens must be between 0 and 32768")
			} else {
				action.MaxTokens = value
			}
		}
		action.Permission = "ai.use"
		if rawPerm, exists := obj["permission"]; exists && rawPerm != nil {
			value, ok := stringValue(rawPerm)
			if !ok || !validPermission(value) {
				p.add(path+".permission", "permission must be a valid permission string")
			} else {
				action.Permission = value
			}
		}
		reply := true
		if rawReply, exists := obj["reply"]; exists && rawReply != nil {
			value, ok := rawReply.(bool)
			if !ok {
				p.add(path+".reply", "reply must be a boolean")
			} else {
				reply = value
			}
		}
		action.Reply = &reply
	case ActionHTTP:
		checkFields(p, path, obj, "type", "on_error", "url", "method", "headers", "body", "timeout", "permission")
		url, ok := stringValue(obj["url"])
		if !ok || url == "" {
			p.add(path+".url", "url template is required")
		} else if len(url) > 2048 {
			p.add(path+".url", "url template exceeds 2048 bytes")
		} else if compile("url", url) {
			action.URL = url
		}
		action.Method = "GET"
		if rawMethod, exists := obj["method"]; exists && rawMethod != nil {
			value, ok := stringValue(rawMethod)
			switch strings.ToUpper(value) {
			case "GET", "POST", "PUT", "PATCH", "DELETE":
				if ok {
					action.Method = strings.ToUpper(value)
				}
			default:
				p.add(path+".method", "unsupported http method %q", value)
			}
		}
		if rawHeaders, exists := obj["headers"]; exists && rawHeaders != nil {
			headers, err := stringMap(rawHeaders)
			if err != nil {
				p.addErr(path+".headers", err)
			} else if len(headers) > HardMaxHeaders {
				p.add(path+".headers", "headers count %d exceeds limit %d", len(headers), HardMaxHeaders)
			} else {
				for key, value := range headers {
					hpath := path + ".headers." + key
					if !validHeaderName(key) {
						p.add(hpath, "invalid header name %q", key)
						continue
					}
					if len(value) > 1024 {
						p.add(hpath, "header value exceeds 1024 bytes")
						continue
					}
					_, hasSecret, err := parseSecretValue(value, secretSet(p.secrets))
					if err != nil {
						p.addErr(hpath, err)
						continue
					}
					if hasSecret {
						action.Headers = setStringMap(action.Headers, key, value)
						continue
					}
					if _, err := compileTemplate(value, p.limits.MaxTemplateBytes); err != nil {
						p.addErr(hpath, err)
						continue
					}
					action.Headers = setStringMap(action.Headers, key, value)
				}
			}
		}
		if rawBody, exists := obj["body"]; exists && rawBody != nil {
			value, ok := rawBody.(string)
			if !ok {
				p.add(path+".body", "body must be a template string")
			} else if compile("body", value) {
				action.Body = value
				action.bodySet = true
			}
		}
		if rawTimeout, exists := obj["timeout"]; exists && rawTimeout != nil {
			value, err := durationValue(rawTimeout)
			if err != nil {
				p.addErr(path+".timeout", err)
			} else if value <= 0 || value > HardMaxRuleTimeout {
				p.add(path+".timeout", "timeout must be > 0 and <= %s", HardMaxRuleTimeout)
			} else {
				action.Timeout = value.String()
			}
		}
		if rawPerm, exists := obj["permission"]; exists && rawPerm != nil {
			value, ok := stringValue(rawPerm)
			if !ok || !validPermission(value) {
				p.add(path+".permission", "permission must be a valid permission string")
			} else {
				action.Permission = value
			}
		}
	case ActionState:
		checkFields(p, path, obj, "type", "on_error", "op", "scope", "key", "value", "delta", "ttl")
		op, ok := stringValue(obj["op"])
		switch op {
		case "set", "delete", "increment":
			if ok {
				action.Op = op
			}
		default:
			p.add(path+".op", "unsupported state op %q (want set|delete|increment)", op)
		}
		action.Scope = "chat"
		if rawScope, exists := obj["scope"]; exists && rawScope != nil {
			value, ok := stringValue(rawScope)
			if !ok || (value != "chat" && value != "account") {
				p.add(path+".scope", "scope must be chat or account")
			} else {
				action.Scope = value
			}
		}
		key, ok := stringValue(obj["key"])
		if !ok || key == "" {
			p.add(path+".key", "state key template is required")
		} else if compile("key", key) {
			action.Key = key
		}
		if rawValue, exists := obj["value"]; exists && rawValue != nil {
			value, ok := rawValue.(string)
			if !ok {
				p.add(path+".value", "value must be a template string")
			} else if compile("value", value) {
				action.Value = value
				action.valueSet = true
			}
		}
		if action.Op == "set" && action.Value == "" && strings.TrimSpace(action.Key) != "" {
			p.add(path+".value", "state set requires value")
		}
		if rawDelta, exists := obj["delta"]; exists && rawDelta != nil {
			value, ok := intValue(rawDelta)
			if !ok {
				p.add(path+".delta", "delta must be an integer")
			} else if action.Op != "increment" {
				p.add(path+".delta", "delta is only valid for state increment")
			} else {
				action.Delta = value
			}
		}
		if action.Op == "increment" && action.Delta == 0 {
			if _, exists := obj["delta"]; !exists {
				action.Delta = 1
			}
		}
		if rawTTL, exists := obj["ttl"]; exists && rawTTL != nil {
			value, err := durationValue(rawTTL)
			if err != nil {
				p.addErr(path+".ttl", err)
			} else if value <= 0 || value > 30*24*time.Hour {
				p.add(path+".ttl", "ttl must be > 0 and <= 720h")
			} else if action.Op == "delete" {
				p.add(path+".ttl", "ttl is not valid for state delete")
			} else {
				action.TTL = value.String()
			}
		}
	case ActionEgress:
		checkFields(p, path, obj, "type", "on_error", "text", "kind", "chat_id", "user_id", "permission")
		text, ok := stringValue(obj["text"])
		if !ok || text == "" {
			p.add(path+".text", "egress text template is required")
		} else if compile("text", text) {
			action.Text = text
		}
		action.Kind = "notice"
		if rawKind, exists := obj["kind"]; exists && rawKind != nil {
			value, ok := stringValue(rawKind)
			if !ok || !validEventKind(value) {
				p.add(path+".kind", "unsupported event kind %q", value)
			} else {
				action.Kind = value
			}
		}
		egressFields := []struct {
			name   string
			target *string
			set    *bool
		}{
			{"chat_id", &action.ChatID, &action.chatIDSet},
			{"user_id", &action.UserID, &action.userIDSet},
		}
		for _, field := range egressFields {
			if rawValue, exists := obj[field.name]; exists && rawValue != nil {
				value, ok := rawValue.(string)
				if !ok {
					p.add(path+"."+field.name, "%s must be a template string", field.name)
				} else if compile(field.name, value) {
					*field.target = value
					*field.set = true
				}
			}
		}
		if rawPerm, exists := obj["permission"]; exists && rawPerm != nil {
			value, ok := stringValue(rawPerm)
			if !ok || !validPermission(value) {
				p.add(path+".permission", "permission must be a valid permission string")
			} else {
				action.Permission = value
			}
		}
	default:
		p.add(path+".type", "unsupported action type %q", actionType)
	}
	return action, true
}

// validateFSMAction 校验 workflow fsm 动作引用的 machine/state 声明（#586）。
//
// 策略：
//   - machine 必须在该文档 machines 段声明（同名其它插件已注册时仍需声明元数据，
//     builtin/workflow 会复用已有 FSM Definition）；
//   - 静态 state（不含模板动作）必须属于 machine.states；若声明了 transitions，
//     还必须从 initial 可达；
//   - 模板化 state 允许用于已声明 machine（声明 states 即允许值集合），由运行期
//     在写入会话前再次校验渲染结果属于 states 且满足 transitions（dry-run 只校验
//     声明集合，不读写 FSM 会话）。
func (p *parseState) validateFSMAction(path, machineName, stateTemplate string) {
	machine, ok := p.machinesByName[machineName]
	if !ok {
		p.add(path+".machine", "machine %q is not declared in machines", machineName)
		return
	}
	if stateTemplate == "" || !p.machineValid[machineName] {
		return
	}
	// 模板驱动 state 无法静态求值；保留到执行期按声明状态/迁移表校验。
	if strings.Contains(stateTemplate, "{{") {
		return
	}
	target := strings.TrimSpace(stateTemplate)
	if !validStateName(target) {
		p.add(path+".state", "state %q is not a valid state name", target)
		return
	}
	if !machineHasState(machine, target) {
		p.add(path+".state", "state %q is not declared in machine %q", target, machineName)
		return
	}
	if len(machine.Transitions) > 0 && !machineReachable(machine, target) {
		p.add(path+".state", "state %q is not reachable from initial %q in machine %q transitions",
			target, machine.Initial, machineName)
	}
}

func machineHasState(machine Machine, state string) bool {
	return slices.Contains(machine.States, state)
}

func machineReachable(machine Machine, target string) bool {
	if target == machine.Initial {
		return true
	}
	seen := map[string]struct{}{machine.Initial: {}}
	queue := []string{machine.Initial}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, tr := range machine.Transitions {
			if tr.From != current && tr.From != "*" {
				continue
			}
			if tr.To == target {
				return true
			}
			if _, ok := seen[tr.To]; !ok {
				seen[tr.To] = struct{}{}
				queue = append(queue, tr.To)
			}
		}
	}
	return false
}

func (p *parseState) compileDocument(doc *Document) *compiledDocument {
	compiled := &compiledDocument{
		doc:         doc,
		byID:        make(map[string]*compiledRule, len(doc.Rules)),
		exposedDefs: make(map[string]ExposedCommand, len(doc.ExposedCommands)),
		machines:    make(map[string]Machine, len(doc.Machines)),
		redactor:    NewRedactor(SecretsFromDocument(doc.Secrets)...),
	}
	for _, exposed := range doc.ExposedCommands {
		compiled.exposedDefs[exposed.Name] = exposed
	}
	for _, machine := range doc.Machines {
		compiled.machines[machine.Name] = machine
	}
	for i := range doc.Rules {
		rule := &doc.Rules[i]
		cr := p.compileRule(compiled, rule, i)
		compiled.rules = append(compiled.rules, cr)
		compiled.byID[rule.ID] = cr
	}
	sort.SliceStable(compiled.rules, func(i, j int) bool {
		a, b := compiled.rules[i], compiled.rules[j]
		if a.rule.Priority == b.rule.Priority {
			return a.rule.ID < b.rule.ID
		}
		return a.rule.Priority < b.rule.Priority
	})
	for i, cr := range compiled.rules {
		cr.order = i
	}
	doc.compiled = compiled
	return compiled
}

func (p *parseState) compileRule(compiled *compiledDocument, rule *Rule, index int) *compiledRule {
	cr := &compiledRule{rule: rule, index: index}
	trigger := &rule.Trigger
	ct := compiledTrigger{
		kind:        trigger.Type,
		command:     trigger.Command,
		prefix:      trigger.Prefix,
		connector:   trigger.Connector,
		chatIsGroup: trigger.ChatIsGroup,
	}
	if len(trigger.Kinds) > 0 {
		ct.kinds = make(map[string]struct{}, len(trigger.Kinds))
		for _, kind := range trigger.Kinds {
			ct.kinds[kind] = struct{}{}
		}
	}
	if trigger.Every != "" {
		ct.every, _ = time.ParseDuration(trigger.Every)
	}
	if trigger.After != "" {
		ct.after, _ = time.ParseDuration(trigger.After)
	}
	if trigger.Cron != "" {
		ct.cron, _ = scheduler.ParseCron(trigger.Cron)
	}
	ct.chatID = compileOptional(trigger.ChatID, trigger.chatIDSet, p.limits.MaxTemplateBytes)
	cr.trigger = ct
	for i := range rule.Conditions {
		cond := &rule.Conditions[i]
		cc := compiledCondition{condition: cond}
		cc.values = stringSet(cond.Values)
		cc.ids = stringSet(cond.IDs)
		cc.permissionsAny = append([]string(nil), cond.AnyOf...)
		cc.permissionsAll = append([]string(nil), cond.AllOf...)
		switch cond.Type {
		case ConditionState:
			cc.key, _ = compileTemplate(cond.Key, p.limits.MaxTemplateBytes)
			// 显式空字符串同样必须编译为模板指针，避免被当成未配置而跳过比较（#567）。
			cc.equals = compileOptional(cond.Equals, cond.equalsSet, p.limits.MaxTemplateBytes)
			cc.notEquals = compileOptional(cond.NotEquals, cond.notEqualsSet, p.limits.MaxTemplateBytes)
		case ConditionText:
			// 显式 value（含 ""）必须编译；省略才回落事件正文（#690）。
			cc.value = compileOptional(cond.Value, cond.valueSet, p.limits.MaxTemplateBytes)
			cc.pattern = cond.Pattern
			if cond.Op == "regex" {
				expr := cond.Pattern
				if cond.CaseSensitive != nil && !*cond.CaseSensitive {
					expr = "(?i)" + expr
				}
				cc.regex, _ = regexp.Compile(expr)
			}
		case ConditionExpression:
			cc.expr, _ = parseExpression(cond.Expr)
		case ConditionTime:
			cc.afterMin = -1
			cc.beforeMin = -1
			if cond.After != "" {
				cc.afterMin, _ = parseClockMinutes(cond.After)
			}
			if cond.Before != "" {
				cc.beforeMin, _ = parseClockMinutes(cond.Before)
			}
		case ConditionRate:
			cc.window, _ = time.ParseDuration(cond.Window)
		}
		cr.conditions = append(cr.conditions, cc)
	}
	for i := range rule.Actions {
		action := &rule.Actions[i]
		ca := compiledAction{action: action, reply: true, index: i}
		switch action.Type {
		case ActionReply, ActionSend, ActionEgress:
			// reply/send/egress 的 text 为必填非空模板，校验阶段已拒绝空串。
			ca.text, _ = compileTemplate(action.Text, p.limits.MaxTemplateBytes)
			// send/egress 的可选 chat_id / user_id：显式空串编译为空模板，省略才为 nil。
			ca.chatID = compileOptional(action.ChatID, action.chatIDSet, p.limits.MaxTemplateBytes)
			ca.userID = compileOptional(action.UserID, action.userIDSet, p.limits.MaxTemplateBytes)
		case ActionCommand:
			for _, arg := range action.Args {
				// #611/#690：空字符串参数也必须编译为空模板（render 得到 ""）。
				tmpl, _ := compileTemplate(arg, p.limits.MaxTemplateBytes)
				ca.args = append(ca.args, tmpl)
			}
		case ActionFSM:
			ca.state, _ = compileTemplate(action.State, p.limits.MaxTemplateBytes)
			if len(action.Data) > 0 {
				ca.data = make(map[string]*compiledTemplate, len(action.Data))
				keys := make([]string, 0, len(action.Data))
				for key := range action.Data {
					keys = append(keys, key)
				}
				sort.Strings(keys)
				for _, key := range keys {
					// data 键存在即显式配置，空值也编译为空模板（#690）。
					ca.data[key] = compileOptional(action.Data[key], true, p.limits.MaxTemplateBytes)
				}
			}
		case ActionAI:
			ca.prompt, _ = compileTemplate(action.Prompt, p.limits.MaxTemplateBytes)
			ca.system = compileOptional(action.System, action.systemSet, p.limits.MaxTemplateBytes)
			if action.Reply != nil {
				ca.reply = *action.Reply
			}
		case ActionHTTP:
			ca.url, _ = compileTemplate(action.URL, p.limits.MaxTemplateBytes)
			ca.body = compileOptional(action.Body, action.bodySet, p.limits.MaxTemplateBytes)
			if action.Timeout != "" {
				ca.timeout, _ = time.ParseDuration(action.Timeout)
			}
			keys := make([]string, 0, len(action.Headers))
			for key := range action.Headers {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			known := secretSet(p.secrets)
			for _, key := range keys {
				value := action.Headers[key]
				header := compiledHeader{name: key, raw: value}
				segments, hasSecret, err := parseSecretValue(value, known)
				if err == nil && hasSecret {
					header.segments = segments
					header.literal = true
				} else {
					// header 键存在即显式配置，空值也编译为空模板。
					header.tmpl = compileOptional(value, true, p.limits.MaxTemplateBytes)
				}
				ca.headers = append(ca.headers, header)
			}
		case ActionState:
			ca.stateKey, _ = compileTemplate(action.Key, p.limits.MaxTemplateBytes)
			ca.value = compileOptional(action.Value, action.valueSet, p.limits.MaxTemplateBytes)
			if action.TTL != "" {
				ca.ttl, _ = time.ParseDuration(action.TTL)
			}
		}
		cr.actions = append(cr.actions, ca)
	}
	_ = compiled
	return cr
}

// compileOptional 编译可选模板字段，区分“省略”与“显式空字符串”（#690）。
//
// present 表示字段在配置中显式出现（包括 value/chat_id/body/data 值等为 ""）。
// 只有未出现且原始值为空时才返回 nil；显式空字符串编译为非 nil 空模板并渲染 ""，
// 避免校验接受却在编译时被静默丢弃。校验阶段已拒绝非法模板，此处保持忽略错误的约定。
func compileOptional(raw string, present bool, maxBytes int) *compiledTemplate {
	if !present && raw == "" {
		return nil
	}
	tmpl, err := compileTemplate(raw, maxBytes)
	if err != nil {
		return nil
	}
	return tmpl
}

func secretSet(secrets map[string]string) map[string]struct{} {
	out := make(map[string]struct{}, len(secrets))
	for name := range secrets {
		out[name] = struct{}{}
	}
	return out
}

func setStringMap(in map[string]string, key, value string) map[string]string {
	if in == nil {
		in = make(map[string]string)
	}
	in[key] = value
	return in
}

func stringSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		out[value] = struct{}{}
	}
	return out
}

// ---- 解析工具 ----

func checkFields(p *parseState, path string, obj map[string]any, allowed ...string) {
	set := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		set[key] = struct{}{}
	}
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, ok := set[key]; !ok {
			p.add(path+"."+key, "unknown field")
		}
	}
}

func intValue(raw any) (int, bool) {
	switch value := raw.(type) {
	case int:
		return value, true
	case int64:
		return int(value), true
	case int32:
		return int(value), true
	case uint:
		return int(value), true
	case uint64:
		if value > uint64(^uint(0)>>1) {
			return 0, false
		}
		return int(value), true
	case float64:
		if value != float64(int(value)) {
			return 0, false
		}
		return int(value), true
	case float32:
		return intValue(float64(value))
	default:
		return 0, false
	}
}

func boolValue(raw any) (bool, bool) {
	value, ok := raw.(bool)
	return value, ok
}

func stringValue(raw any) (string, bool) {
	value, ok := raw.(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(value), true
}

func durationValue(raw any) (time.Duration, error) {
	switch value := raw.(type) {
	case time.Duration:
		return value, nil
	case string:
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return 0, errors.New("duration is empty")
		}
		parsed, err := time.ParseDuration(trimmed)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", value)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("expected duration string, got %T", raw)
	}
}

// commandArgList 解析 command 动作的原始参数模板列表（#611）。
// 与通用 stringList 不同，这里保留空字符串与前后空白，确保渲染后的参数
// 与配置值一致；非字符串元素仍按路径报错。
func commandArgList(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	switch list := raw.(type) {
	case []string:
		return append([]string(nil), list...), nil
	case []any:
		out := make([]string, 0, len(list))
		for i, item := range list {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("element %d: expected string, got %T", i, item)
			}
			out = append(out, value)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected string list, got %T", raw)
	}
}

func stringList(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	switch list := raw.(type) {
	case []string:
		out := make([]string, 0, len(list))
		for _, item := range list {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				return nil, errors.New("list contains empty string")
			}
			out = append(out, trimmed)
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(list))
		for i, item := range list {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("element %d: expected string, got %T", i, item)
			}
			trimmed := strings.TrimSpace(value)
			if trimmed == "" {
				return nil, fmt.Errorf("element %d: empty string", i)
			}
			out = append(out, trimmed)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected string list, got %T", raw)
	}
}

func requiredStringList(raw any, field string) ([]string, error) {
	if raw == nil {
		return nil, fmt.Errorf("%s is required", field)
	}
	values, err := stringList(raw)
	if err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("%s must not be empty", field)
	}
	return values, nil
}

func eventKindList(raw any) ([]string, error) {
	values, err := requiredStringList(raw, "kinds")
	if err != nil {
		return nil, err
	}
	for i, kind := range values {
		if !validEventKind(kind) {
			return nil, fmt.Errorf("element %d: unsupported event kind %q", i, kind)
		}
	}
	return values, nil
}

func requiredEventKinds(raw any) ([]string, error) {
	return eventKindList(raw)
}

func permissionList(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	values, err := stringList(raw)
	if err != nil {
		return nil, err
	}
	for i, value := range values {
		if !validPermission(value) {
			return nil, fmt.Errorf("element %d: invalid permission %q", i, value)
		}
	}
	return values, nil
}

func stringMap(raw any) (map[string]string, error) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected mapping, got %T", raw)
	}
	out := make(map[string]string, len(obj))
	for key, value := range obj {
		str, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("key %q: expected string, got %T", key, value)
		}
		out[strings.TrimSpace(key)] = str
	}
	return out, nil
}

func readBoolPtr(p *parseState, path string, raw any, target **bool) {
	if raw == nil {
		return
	}
	value, ok := raw.(bool)
	if !ok {
		p.add(path, "must be a boolean")
		return
	}
	*target = &value
}

func parseClockField(p *parseState, path string, raw any, field string) (string, bool) {
	if raw == nil {
		return "", false
	}
	value, ok := raw.(string)
	if !ok {
		p.add(path, "%s must be HH:MM (UTC)", field)
		return "", false
	}
	return strings.TrimSpace(value), true
}

func parseClockMinutes(raw string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, false
	}
	hour, err1 := strconv.Atoi(parts[0])
	minute, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, false
	}
	return hour*60 + minute, true
}

func validRuleID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == ':' {
			continue
		}
		return false
	}
	return true
}

func validIdentifier(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func validStateName(name string) bool {
	return validIdentifier(name)
}

func validCommandName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == ':' {
			continue
		}
		return false
	}
	return true
}

func validConnectorName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	first := name[0]
	if (first < 'a' || first > 'z') && (first < 'A' || first > 'Z') && (first < '0' || first > '9') {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func validPermission(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func validHeaderName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		}
		return false
	}
	return true
}

func validEventKind(kind string) bool {
	switch kind {
	case "unknown", "private_message", "group_message", "guild_message", "notice",
		"request", "system", "interaction", "reaction", "member_join", "member_leave",
		"member_update", "message_update", "message_delete", "bot_added", "bot_removed",
		"friend_added", "friend_removed", "msg_permission_change", "channel_change",
		"guild_change", "message_audit", "synthetic":
		return true
	default:
		return false
	}
}
