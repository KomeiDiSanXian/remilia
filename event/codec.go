package event

import (
	"errors"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

var (
	// ErrMissingSchema 表示 wire 事件没有 schema。
	ErrMissingSchema = errors.New("event: missing schema")
	// ErrUnsupportedSchema 表示事件来自更新的 schema。
	ErrUnsupportedSchema = errors.New("event: unsupported schema")
)

// Marshal 校验并编码事件；Schema 为 0 时填充当前版本。
func Marshal(e Event) ([]byte, error) {
	if e.Schema == 0 {
		e.Schema = SchemaVersion
	}
	if err := e.Validate(); err != nil {
		return nil, err
	}
	return jsonx.Marshal(e)
}

// Unmarshal 解码事件并校验 schema。
func Unmarshal(data []byte) (Event, error) {
	var e Event
	if err := jsonx.Unmarshal(data, &e); err != nil {
		return Event{}, err
	}
	if e.Schema == 0 {
		return Event{}, ErrMissingSchema
	}
	if e.Schema > SchemaVersion {
		return Event{}, fmt.Errorf("%w: got %d, current %d", ErrUnsupportedSchema, e.Schema, SchemaVersion)
	}
	if err := e.Validate(); err != nil {
		return Event{}, err
	}
	return e, nil
}
