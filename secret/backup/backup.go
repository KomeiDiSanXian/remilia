// Package backup 提供可选的敏感状态/审计备份记录信封加密（#429）。
//
// 默认格式是逐行 JSON：
//   - schema=1 行只包含 sealed 字段；明文记录 JSON 以 backup scope（建议
//     "backup:"+account.Key()）经 envelope.Keyring 认证加密，key id 位于密文头；
//   - schema=0 行是历史未加密备份（namespace/key/value base64），在策略允许时
//     仍可读取；写入端在启用加密时永远不会生成明文行。
package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// Schema 版本：1 = 信封加密行，0 = 历史明文行。
const (
	SchemaEncrypted = 1
	SchemaLegacy    = 0
)

// MaxLineBytes 限制单行大小，避免损坏/恶意备份耗尽内存。
const MaxLineBytes = 32 << 20

// Record 是一条状态记录（明文仅在内存中）。
type Record struct {
	Namespace string
	Key       string
	Value     []byte
}

type sealedLine struct {
	Schema int    `json:"schema"`
	Sealed string `json:"sealed,omitempty"`
}

type legacyLine struct {
	Schema    int    `json:"schema"`
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Value     string `json:"value"`
}

type plainRecord struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Value     string `json:"value"`
}

// Encode 把记录写入备份流。
//
// keyring 非 nil 时所有记录使用 scope 加密（新写入始终加密）；keyring 为 nil
// 时写出历史明文格式，仅用于未启用加密的兼容部署。
func Encode(w io.Writer, scope string, keyring *envelope.Keyring, records []Record) error {
	if w == nil {
		return errors.New("secret/backup: writer is required")
	}
	if keyring != nil && scope == "" {
		return fmt.Errorf("%w: backup scope is required", envelope.ErrScopeMismatch)
	}
	for i, rec := range records {
		if err := writeRecord(w, scope, keyring, rec); err != nil {
			return fmt.Errorf("secret/backup: record %d: %w", i, err)
		}
	}
	return nil
}

func writeRecord(w io.Writer, scope string, keyring *envelope.Keyring, rec Record) error {
	if keyring == nil {
		line := legacyLine{
			Schema:    SchemaLegacy,
			Namespace: rec.Namespace,
			Key:       rec.Key,
			Value:     base64.StdEncoding.EncodeToString(rec.Value),
		}
		raw, err := jsonx.Marshal(line)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", raw)
		return err
	}
	plain, err := jsonx.Marshal(plainRecord{
		Namespace: rec.Namespace,
		Key:       rec.Key,
		Value:     base64.StdEncoding.EncodeToString(rec.Value),
	})
	if err != nil {
		return err
	}
	sealed, err := keyring.Seal(scope, plain)
	if err != nil {
		return err
	}
	raw, err := jsonx.Marshal(sealedLine{
		Schema: SchemaEncrypted,
		Sealed: base64.StdEncoding.EncodeToString(sealed),
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", raw)
	return err
}

// Decode 读取备份流并返回明文记录。
//
// 加密行使用 scope/keyring 解密；scope 不匹配返回 envelope.ErrScopeMismatch，
// key id 未知/错误密钥/损坏分别返回类型化 envelope 错误。allowLegacy 为 true 时
// 接受 schema=0 历史明文行。
func Decode(r io.Reader, scope string, keyring *envelope.Keyring, allowLegacy bool) ([]Record, error) {
	if r == nil {
		return nil, errors.New("secret/backup: reader is required")
	}
	reader := bufio.NewReaderSize(r, 64<<10)
	var out []Record
	lineNo := 0
	for {
		line, err := readBoundedLine(reader)
		if errors.Is(err, io.EOF) && len(line) == 0 {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("secret/backup: line %d: %w", lineNo+1, err)
		}
		lineNo++
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			if errors.Is(err, io.EOF) {
				break
			}
			continue
		}
		rec, decErr := decodeLine(line, scope, keyring, allowLegacy)
		if decErr != nil {
			return nil, fmt.Errorf("secret/backup: line %d: %w", lineNo, decErr)
		}
		out = append(out, rec)
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return out, nil
}

func readBoundedLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return buf, err
		}
		buf = append(buf, chunk...)
		if len(buf) > MaxLineBytes {
			return nil, fmt.Errorf("%w: backup line exceeds %d bytes", envelope.ErrCorrupt, MaxLineBytes)
		}
		if !isPrefix {
			return buf, nil
		}
	}
}

func decodeLine(line []byte, scope string, keyring *envelope.Keyring, allowLegacy bool) (Record, error) {
	var probe struct {
		Schema int `json:"schema"`
	}
	if err := jsonx.Unmarshal(line, &probe); err != nil {
		return Record{}, envelope.ErrCorrupt
	}
	switch probe.Schema {
	case SchemaEncrypted:
		if keyring == nil {
			return Record{}, fmt.Errorf("%w: backup is encrypted but no keyring is configured", envelope.ErrNoKey)
		}
		var lineObj sealedLine
		if err := jsonx.Unmarshal(line, &lineObj); err != nil || lineObj.Sealed == "" {
			return Record{}, envelope.ErrCorrupt
		}
		blob, err := base64.StdEncoding.DecodeString(lineObj.Sealed)
		if err != nil {
			return Record{}, envelope.ErrCorrupt
		}
		plain, err := keyring.Open(scope, blob)
		if err != nil {
			return Record{}, err
		}
		var rec plainRecord
		if err := jsonx.Unmarshal(plain, &rec); err != nil {
			return Record{}, envelope.ErrCorrupt
		}
		if rec.Namespace == "" || rec.Key == "" {
			return Record{}, envelope.ErrCorrupt
		}
		value, err := base64.StdEncoding.DecodeString(rec.Value)
		if err != nil {
			return Record{}, envelope.ErrCorrupt
		}
		return Record{Namespace: rec.Namespace, Key: rec.Key, Value: value}, nil
	case SchemaLegacy:
		if !allowLegacy {
			return Record{}, fmt.Errorf("%w: legacy plaintext backup record rejected", envelope.ErrPlaintext)
		}
		var lineObj legacyLine
		if err := jsonx.Unmarshal(line, &lineObj); err != nil || lineObj.Namespace == "" || lineObj.Key == "" {
			return Record{}, envelope.ErrCorrupt
		}
		value, err := base64.StdEncoding.DecodeString(lineObj.Value)
		if err != nil {
			return Record{}, envelope.ErrCorrupt
		}
		return Record{Namespace: lineObj.Namespace, Key: lineObj.Key, Value: value}, nil
	default:
		return Record{}, envelope.ErrCorrupt
	}
}

// Snapshot 从 state.Store 读取给定 namespaces 的全部记录（明文值）。
func Snapshot(ctx context.Context, store state.Store, namespaces []string) ([]Record, error) {
	if store == nil {
		return nil, errors.New("secret/backup: store is required")
	}
	var out []Record
	for _, ns := range namespaces {
		if err := state.ValidateNamespace(ns); err != nil {
			return nil, err
		}
		items, err := store.List(ctx, ns, "", 0)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			out = append(out, Record{
				Namespace: ns,
				Key:       item.Key,
				Value:     state.CloneValue(item.Value),
			})
		}
	}
	return out, nil
}

// Restore 把解密后的记录写回 state.Store（Put 覆盖同 key）。
func Restore(ctx context.Context, store state.Store, records []Record) error {
	if store == nil {
		return errors.New("secret/backup: store is required")
	}
	for _, rec := range records {
		if err := store.Put(ctx, rec.Namespace, rec.Key, rec.Value); err != nil {
			return fmt.Errorf("secret/backup: restore %s/%s: %w", rec.Namespace, rec.Key, err)
		}
	}
	return nil
}

// CreatedAt 仅是占位时间辅助，便于调用方在 manifest 中使用确定性时间源。
func CreatedAt(now func() time.Time) time.Time {
	if now == nil {
		return time.Now().UTC()
	}
	return now().UTC()
}
