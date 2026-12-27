package plugin

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const configTagName = "plugin"

// SchemaFor derives a ConfigSchema from the exported fields of a Go config struct.
//
// The config key comes from the `yaml` tag (preferred), then the `json` tag, then a
// snake_case conversion of the Go field name. A `plugin:"-"` tag skips the field.
// Optional metadata uses a single `plugin` tag with semicolon-separated options:
//
//	required
//	secret
//	file_path
//	must_exist
//	description=<text>
//	default=<value>
//	enum=<a,b,...>
//	pattern=<re2>
//	min=<number>
//	max=<number>
//	required_if=<key>:<op>[:<value|a,b,...>]
//	when=<key>:<op>[:<value|a,b,...>]
//
// Supported field types are string, signed/unsigned integers, floats, bool,
// time.Duration, []string and any (interface{} / alias). Pointer fields to a
// supported scalar type are allowed and stay nil when the key is absent.
//
// SchemaFor returns an error for unsupported field types or invalid tags; the
// result is validated with ValidateConfigSchema before being returned.
func SchemaFor[T any]() ([]ConfigField, error) {
	typ := reflect.TypeFor[T]()
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct {
		return nil, fmt.Errorf("plugin: config schema for %s: want a struct, got %s", typ, typ.Kind())
	}
	fields, _, err := buildTypedConfig(typ)
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("plugin: config schema for %s: no exported config fields", typ)
	}
	if err := ValidateConfigSchema(fields); err != nil {
		return nil, fmt.Errorf("plugin: config schema for %s: %w", typ, err)
	}
	return fields, nil
}

// MustSchemaFor is SchemaFor for descriptor literals; it panics with the wrapped
// error when T cannot be mapped to a valid ConfigSchema.
func MustSchemaFor[T any]() []ConfigField {
	schema, err := SchemaFor[T]()
	if err != nil {
		panic(err)
	}
	return schema
}

// DecodeConfig validates raw with the schema derived from T, applies defaults and
// decodes the validated map into T. It uses the same validation rules as
// ValidateConfig, Host setup, Reload and Registry.ValidatePluginConfigs; the
// reserved "enabled" key is tolerated. Secret values are never included in errors.
func DecodeConfig[T any](raw map[string]any) (T, error) {
	var zero T
	typ := reflect.TypeFor[T]()
	target := typ
	if target.Kind() == reflect.Pointer {
		target = target.Elem()
	}
	if target.Kind() != reflect.Struct {
		return zero, fmt.Errorf("plugin: decode config for %s: want a struct, got %s", typ, target.Kind())
	}
	fields, decoded, err := buildTypedConfig(target)
	if err != nil {
		return zero, err
	}
	if len(fields) == 0 {
		return zero, fmt.Errorf("plugin: decode config for %s: no exported config fields", typ)
	}
	if err := ValidateConfigSchema(fields); err != nil {
		return zero, fmt.Errorf("plugin: config schema for %s: %w", typ, err)
	}
	validated, err := validateConfig(fields, raw, map[string]bool{"enabled": true})
	if err != nil {
		return zero, fmt.Errorf("plugin: config for %s: %w", typ, err)
	}

	value := reflect.New(target).Elem()
	for _, field := range decoded {
		rawValue, ok := validated[field.key]
		if !ok {
			continue
		}
		dst := value.FieldByIndex(field.index)
		if err := assignConfigValue(dst, rawValue, field.key, field.secret); err != nil {
			return zero, fmt.Errorf("plugin: decode config for %s: config key %q: %w", typ, field.key, err)
		}
	}
	if typ.Kind() == reflect.Pointer {
		out := reflect.New(target)
		out.Elem().Set(value)
		return out.Interface().(T), nil
	}
	return value.Interface().(T), nil
}

// DecodeConfig 解码当前 Context.Config（nil Context 或 nil Config 按空配置处理），
// 使用与包级 DecodeConfig 完全相同的校验、默认值与脱敏规则。
func (c *Context) DecodeConfig[T any]() (T, error) {
	var raw map[string]any
	if c != nil {
		raw = c.Config
	}
	return DecodeConfig[T](raw)
}

type typedConfigField struct {
	index  []int
	key    string
	secret bool
}

func buildTypedConfig(typ reflect.Type) ([]ConfigField, []typedConfigField, error) {
	schema := make([]ConfigField, 0, typ.NumField())
	decoded := make([]typedConfigField, 0, typ.NumField())
	for i := range typ.NumField() {
		sf := typ.Field(i)
		if sf.Anonymous {
			return nil, nil, fmt.Errorf("plugin: config schema for %s: embedded/anonymous field %q is not supported; use named fields", typ, sf.Name)
		}
		if sf.PkgPath != "" {
			continue // unexported
		}
		key, skip, err := configFieldKey(sf)
		if err != nil {
			return nil, nil, fmt.Errorf("plugin: config schema for %s: field %s: %w", typ, sf.Name, err)
		}
		if skip {
			continue
		}
		field, err := typedConfigFieldFrom(sf, key)
		if err != nil {
			return nil, nil, fmt.Errorf("plugin: config schema for %s: field %s: %w", typ, sf.Name, err)
		}
		schema = append(schema, field)
		decoded = append(decoded, typedConfigField{
			index:  []int{i},
			key:    key,
			secret: field.IsSecret(),
		})
	}
	return schema, decoded, nil
}

func configFieldKey(sf reflect.StructField) (key string, skip bool, err error) {
	if raw, ok := sf.Tag.Lookup("yaml"); ok {
		name := strings.TrimSpace(strings.Split(raw, ",")[0])
		if name == "-" {
			return "", true, nil
		}
	}
	if raw, ok := sf.Tag.Lookup(configTagName); ok && strings.TrimSpace(raw) == "-" {
		return "", true, nil
	}
	for _, tagName := range []string{"yaml", "json"} {
		tag, ok := sf.Tag.Lookup(tagName)
		if !ok {
			continue
		}
		name := strings.TrimSpace(strings.Split(tag, ",")[0])
		if name != "" && name != "-" {
			return name, false, nil
		}
	}
	return snakeCaseConfigKey(sf.Name), false, nil
}

func snakeCaseConfigKey(name string) string {
	if name == "" {
		return ""
	}
	var b strings.Builder
	runes := []rune(name)
	for i, r := range runes {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				prev := runes[i-1]
				nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
				if prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9' ||
					prev >= 'A' && prev <= 'Z' && nextLower {
					b.WriteByte('_')
				}
			}
			b.WriteRune(r + ('a' - 'A'))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func typedConfigFieldFrom(sf reflect.StructField, key string) (ConfigField, error) {
	field := ConfigField{Key: key}
	tag, err := parseTypedConfigTag(sf.Tag.Get(configTagName))
	if err != nil {
		return ConfigField{}, err
	}
	field.Description = tag.description
	field.Secret = tag.secret
	field.MustExist = tag.mustExist
	field.Enum = append([]string(nil), tag.enum...)
	field.Pattern = tag.pattern
	field.Min = tag.min
	field.Max = tag.max
	field.Required = tag.required
	field.RequiredIf = tag.requiredIf
	field.When = tag.when

	ft := sf.Type
	base := ft
	if ft.Kind() == reflect.Pointer {
		if ft.Elem().Kind() == reflect.Pointer {
			return ConfigField{}, fmt.Errorf("multi-level pointer type %s is not supported", ft)
		}
		base = ft.Elem()
	}
	field.Type, err = configTypeForGo(base, tag)
	if err != nil {
		return ConfigField{}, err
	}
	if tag.mustExist && field.Type != ConfigTypeFilePath {
		return ConfigField{}, fmt.Errorf("must_exist is only supported for file_path string fields")
	}
	if tag.defaultSet {
		def, err := parseConfigDefault(field.Type, tag.defaultValue)
		if err != nil {
			return ConfigField{}, fmt.Errorf("default: %w", err)
		}
		field.Default = def
	}
	if tag.required && tag.defaultSet {
		return ConfigField{}, fmt.Errorf("required and default cannot be combined")
	}
	return field, nil
}

func configTypeForGo(typ reflect.Type, tag typedConfigTag) (string, error) {
	if typ.Kind() == reflect.Interface && typ.NumMethod() == 0 {
		return ConfigTypeAny, nil
	}
	if typ == reflect.TypeFor[time.Duration]() {
		if tag.secret || tag.filePath {
			return "", fmt.Errorf("type %s only supports default/required/description/min/max/enum metadata", typ)
		}
		return ConfigTypeDuration, nil
	}
	switch typ.Kind() {
	case reflect.String:
		switch {
		case tag.secret && tag.filePath:
			return "", fmt.Errorf("secret and file_path are mutually exclusive")
		case tag.filePath:
			return ConfigTypeFilePath, nil
		case tag.secret:
			return ConfigTypeSecret, nil
		default:
			return ConfigTypeString, nil
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if tag.filePath {
			return "", fmt.Errorf("file_path is only supported for string fields")
		}
		return ConfigTypeInt, nil
	case reflect.Float32, reflect.Float64:
		if tag.filePath {
			return "", fmt.Errorf("file_path is only supported for string fields")
		}
		return ConfigTypeFloat, nil
	case reflect.Bool:
		if tag.filePath {
			return "", fmt.Errorf("file_path is only supported for string fields")
		}
		return ConfigTypeBool, nil
	case reflect.Slice:
		if typ.Elem().Kind() == reflect.String {
			if tag.secret || tag.filePath {
				return "", fmt.Errorf("secret/file_path metadata is not supported for []string fields (pattern/secret applies to elements only via explicit ConfigSchema)")
			}
			return ConfigTypeStringList, nil
		}
		return "", fmt.Errorf("unsupported field type %s (supported: string, int, float, bool, time.Duration, []string, any)", typ)
	default:
		return "", fmt.Errorf("unsupported field type %s (supported: string, int, float, bool, time.Duration, []string, any)", typ)
	}
}

type typedConfigTag struct {
	required     bool
	secret       bool
	filePath     bool
	mustExist    bool
	description  string
	defaultSet   bool
	defaultValue string
	enum         []string
	pattern      string
	min          *float64
	max          *float64
	requiredIf   *ConfigCondition
	when         *ConfigCondition
}

func parseTypedConfigTag(raw string) (typedConfigTag, error) {
	var tag typedConfigTag
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "-" {
		return tag, nil
	}
	seen := make(map[string]bool)
	for item := range strings.SplitSeq(raw, ";") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name := item
		value := ""
		if k, v, ok := strings.Cut(item, "="); ok {
			name = strings.TrimSpace(k)
			value = strings.TrimSpace(v)
		}
		if name == "" {
			return typedConfigTag{}, fmt.Errorf("plugin tag has empty option in %q", raw)
		}
		if seen[name] {
			return typedConfigTag{}, fmt.Errorf("plugin tag option %q is duplicated", name)
		}
		switch name {
		case "required":
			if value != "" {
				return typedConfigTag{}, fmt.Errorf("required does not take a value (got %q)", value)
			}
			tag.required = true
		case "secret":
			if value != "" {
				return typedConfigTag{}, fmt.Errorf("secret does not take a value (got %q)", value)
			}
			tag.secret = true
		case "file_path":
			if value != "" {
				return typedConfigTag{}, fmt.Errorf("file_path does not take a value (got %q)", value)
			}
			tag.filePath = true
		case "must_exist":
			if value != "" {
				return typedConfigTag{}, fmt.Errorf("must_exist does not take a value (got %q)", value)
			}
			tag.mustExist = true
		case "description":
			if value == "" {
				return typedConfigTag{}, fmt.Errorf("description requires a value")
			}
			tag.description = value
		case "default":
			if value == "" {
				return typedConfigTag{}, fmt.Errorf("default requires a value")
			}
			tag.defaultSet = true
			tag.defaultValue = value
		case "enum":
			if value == "" {
				return typedConfigTag{}, fmt.Errorf("enum requires at least one value")
			}
			for part := range strings.SplitSeq(value, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					return typedConfigTag{}, fmt.Errorf("enum contains an empty value")
				}
				tag.enum = append(tag.enum, part)
			}
		case "pattern", "regex":
			if value == "" {
				return typedConfigTag{}, fmt.Errorf("%s requires a value", name)
			}
			if tag.pattern != "" {
				return typedConfigTag{}, fmt.Errorf("pattern and regex are aliases; set only one")
			}
			tag.pattern = value
		case "min":
			n, err := parseTagBound(name, value)
			if err != nil {
				return typedConfigTag{}, err
			}
			tag.min = n
		case "max":
			n, err := parseTagBound(name, value)
			if err != nil {
				return typedConfigTag{}, err
			}
			tag.max = n
		case "required_if":
			cond, err := parseTypedConfigCondition("required_if", value)
			if err != nil {
				return typedConfigTag{}, err
			}
			tag.requiredIf = cond
		case "when":
			cond, err := parseTypedConfigCondition("when", value)
			if err != nil {
				return typedConfigTag{}, err
			}
			tag.when = cond
		default:
			return typedConfigTag{}, fmt.Errorf("unknown plugin tag option %q", name)
		}
		seen[name] = true
	}
	return tag, nil
}

func parseTagBound(name, value string) (*float64, error) {
	if value == "" {
		return nil, fmt.Errorf("%s requires a value", name)
	}
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil, fmt.Errorf("%s %q is not a finite number", name, value)
	}
	return &n, nil
}

func parseTypedConfigCondition(name, value string) (*ConfigCondition, error) {
	if value == "" {
		return nil, fmt.Errorf("%s requires <key>:<op>[:<value>]", name)
	}
	parts := strings.SplitN(value, ":", 3)
	if len(parts) < 2 {
		return nil, fmt.Errorf("%s %q: want <key>:<op>[:<value>]", name, value)
	}
	key := strings.TrimSpace(parts[0])
	op := strings.TrimSpace(parts[1])
	if key == "" || op == "" {
		return nil, fmt.Errorf("%s %q: key and op are required", name, value)
	}
	cond := &ConfigCondition{Key: key, Op: strings.ToLower(op)}
	switch cond.Op {
	case "equals", "not_equals":
		if len(parts) != 3 {
			return nil, fmt.Errorf("%s %q: op %q requires a value", name, value, cond.Op)
		}
		cond.Value = strings.TrimSpace(parts[2])
	case "in", "not_in":
		if len(parts) != 3 || strings.TrimSpace(parts[2]) == "" {
			return nil, fmt.Errorf("%s %q: op %q requires at least one value", name, value, cond.Op)
		}
		for part := range strings.SplitSeq(parts[2], ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return nil, fmt.Errorf("%s %q: empty value in list", name, value)
			}
			cond.Values = append(cond.Values, part)
		}
	case "non_empty", "empty":
		if len(parts) != 2 {
			return nil, fmt.Errorf("%s %q: op %q does not take a value", name, value, cond.Op)
		}
	default:
		return nil, fmt.Errorf("%s %q: unknown op %q (want equals|not_equals|in|not_in|non_empty|empty)", name, value, cond.Op)
	}
	return cond, nil
}

func parseConfigDefault(typ, raw string) (any, error) {
	switch typ {
	case ConfigTypeString, ConfigTypeSecret, ConfigTypeFilePath:
		return raw, nil
	case ConfigTypeDuration:
		if _, err := time.ParseDuration(strings.TrimSpace(raw)); err != nil {
			return nil, fmt.Errorf("invalid duration %q: %w", raw, err)
		}
		return strings.TrimSpace(raw), nil
	case ConfigTypeInt:
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid int %q", raw)
		}
		return n, nil
	case ConfigTypeFloat:
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("invalid finite float %q", raw)
		}
		return f, nil
	case ConfigTypeBool:
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid bool %q", raw)
		}
		return b, nil
	case ConfigTypeStringList:
		if strings.TrimSpace(raw) == "" {
			return []string{}, nil
		}
		out := make([]string, 0)
		for part := range strings.SplitSeq(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return nil, fmt.Errorf("string_list default contains an empty element")
			}
			out = append(out, part)
		}
		return out, nil
	case ConfigTypeAny:
		return raw, nil
	default:
		return nil, fmt.Errorf("unsupported config type %q", typ)
	}
}

func assignConfigValue(dst reflect.Value, raw any, key string, secret bool) error {
	if dst.Kind() == reflect.Pointer {
		ptr := reflect.New(dst.Type().Elem())
		if err := assignConfigValue(ptr.Elem(), raw, key, secret); err != nil {
			return err
		}
		dst.Set(ptr)
		return nil
	}
	if raw == nil {
		return fmt.Errorf("value is nil")
	}
	switch dst.Kind() {
	case reflect.String:
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("expected string value, got %T", raw)
		}
		dst.SetString(s)
		return nil
	case reflect.Bool:
		b, ok := raw.(bool)
		if !ok {
			return fmt.Errorf("expected bool value, got %T", raw)
		}
		dst.SetBool(b)
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if dst.Type() == reflect.TypeFor[time.Duration]() {
			d, err := rawDuration(raw)
			if err != nil {
				return err
			}
			dst.SetInt(int64(d))
			return nil
		}
		n, err := rawInt64(raw, secret)
		if err != nil {
			return err
		}
		if dst.OverflowInt(n) {
			return fmt.Errorf("value overflows %s", dst.Type())
		}
		dst.SetInt(n)
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := rawInt64(raw, secret)
		if err != nil {
			return err
		}
		if n < 0 {
			return fmt.Errorf("value must not be negative for %s", dst.Type())
		}
		u := uint64(n)
		if dst.OverflowUint(u) {
			return fmt.Errorf("value overflows %s", dst.Type())
		}
		dst.SetUint(u)
		return nil
	case reflect.Float32, reflect.Float64:
		f, err := rawFloat64(raw, secret)
		if err != nil {
			return err
		}
		if dst.OverflowFloat(f) {
			return fmt.Errorf("value overflows %s", dst.Type())
		}
		dst.SetFloat(f)
		return nil
	case reflect.Slice:
		if dst.Type().Elem().Kind() != reflect.String {
			return fmt.Errorf("unsupported slice type %s", dst.Type())
		}
		var values []string
		switch v := raw.(type) {
		case []string:
			values = v
		case []any:
			values = make([]string, 0, len(v))
			for _, item := range v {
				s, ok := item.(string)
				if !ok {
					return fmt.Errorf("expected string list element, got %T", item)
				}
				values = append(values, s)
			}
		default:
			return fmt.Errorf("expected string list, got %T", raw)
		}
		out := reflect.MakeSlice(dst.Type(), 0, len(values))
		for _, s := range values {
			out = reflect.Append(out, reflect.ValueOf(s).Convert(dst.Type().Elem()))
		}
		dst.Set(out)
		return nil
	case reflect.Interface:
		if dst.Type().NumMethod() != 0 {
			return fmt.Errorf("unsupported non-empty interface type %s", dst.Type())
		}
		val := reflect.ValueOf(raw)
		if val.IsValid() && !val.Type().AssignableTo(dst.Type()) {
			if !val.Type().Implements(dst.Type()) {
				return fmt.Errorf("value of type %T is not assignable to %s", raw, dst.Type())
			}
		}
		if !val.IsValid() {
			dst.SetZero()
			return nil
		}
		dst.Set(val)
		return nil
	default:
		return fmt.Errorf("unsupported destination type %s", dst.Type())
	}
}

func rawDuration(raw any) (time.Duration, error) {
	switch v := raw.(type) {
	case time.Duration:
		return v, nil
	case string:
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil {
			return 0, fmt.Errorf("invalid duration value")
		}
		return d, nil
	default:
		return 0, fmt.Errorf("expected duration string, got %T", raw)
	}
}

func rawInt64(raw any, secret bool) (int64, error) {
	switch v := raw.(type) {
	case int:
		return int64(v), nil
	case int64:
		return v, nil
	case int32:
		return int64(v), nil
	case uint:
		if uint64(v) > math.MaxInt64 {
			return 0, fmt.Errorf("integer value overflows int64")
		}
		return int64(v), nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("integer value overflows int64")
		}
		return int64(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
			return 0, fmt.Errorf("expected integer value")
		}
		if v < float64(math.MinInt64) || v >= -float64(math.MinInt64) {
			return 0, fmt.Errorf("integer value overflows int64")
		}
		return int64(v), nil
	default:
		if secret {
			return 0, fmt.Errorf("expected integer value")
		}
		return 0, fmt.Errorf("expected integer value, got %T", raw)
	}
}

func rawFloat64(raw any, secret bool) (float64, error) {
	switch v := raw.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, fmt.Errorf("expected finite float value")
		}
		return v, nil
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, fmt.Errorf("expected finite float value")
		}
		return f, nil
	case int, int64, uint, uint64:
		n, err := rawInt64(raw, secret)
		if err != nil {
			return 0, err
		}
		return float64(n), nil
	default:
		if secret {
			return 0, fmt.Errorf("expected float value")
		}
		return 0, fmt.Errorf("expected float value, got %T", raw)
	}
}
