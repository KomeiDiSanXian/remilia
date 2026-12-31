package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

// DefaultMaxLineBytes 限制单行（manifest/header/payload 记录）大小，避免损坏输入耗尽内存。
const DefaultMaxLineBytes = 64 << 20

// StateRecord 是归档中的一条状态记录（明文仅在内存/解密后的流中出现）。
type StateRecord struct {
	Namespace string
	Key       string
	Value     []byte
	ExpiresAt *time.Time
}

// Clone 深拷贝 StateRecord。
func (r StateRecord) Clone() StateRecord {
	out := StateRecord{Namespace: r.Namespace, Key: r.Key, Value: state.CloneValue(r.Value)}
	if r.ExpiresAt != nil {
		t := r.ExpiresAt.UTC()
		out.ExpiresAt = &t
	}
	return out
}

// ToEntry 转换为 state.Entry。
func (r StateRecord) ToEntry() state.Entry {
	e := state.Entry{Namespace: r.Namespace, Key: r.Key, Value: state.CloneValue(r.Value)}
	if r.ExpiresAt != nil {
		t := r.ExpiresAt.UTC()
		e.ExpiresAt = &t
	}
	return e
}

// MediaFile 是媒体缓存组件中的一条文件记录。
type MediaFile struct {
	Path string
	Data []byte
	Mode uint32
}

// Clone 深拷贝 MediaFile。
func (f MediaFile) Clone() MediaFile {
	return MediaFile{Path: f.Path, Data: append([]byte(nil), f.Data...), Mode: f.Mode}
}

type stateLine struct {
	Schema    int        `json:"schema"`
	Namespace string     `json:"namespace"`
	Key       string     `json:"key"`
	Value     []byte     `json:"value"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type stateCore struct {
	Namespace string     `json:"namespace"`
	Key       string     `json:"key"`
	Value     []byte     `json:"value"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type mediaLine struct {
	Schema int    `json:"schema"`
	Path   string `json:"path"`
	Data   []byte `json:"data"`
	Mode   uint32 `json:"mode,omitempty"`
}

type mediaCore struct {
	Path string `json:"path"`
	Data []byte `json:"data"`
	Mode uint32 `json:"mode,omitempty"`
}

type sealedLine struct {
	Schema int    `json:"schema"`
	Sealed string `json:"sealed"`
}

// EncodeStateRecords 把状态记录编码为 state-jsonl/v1 payload。
//
// keyring 非 nil 时每行使用 scope 信封加密（密文头携带 key id），否则写出
// schema=0 明文行（仅用于未启用备份加密的兼容部署）。
func EncodeStateRecords(ctx context.Context, w io.Writer, scope string, keyring *envelope.Keyring, records []StateRecord) error {
	if w == nil {
		return errors.New("backup: writer is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if keyring != nil && strings.TrimSpace(scope) == "" {
		return fmt.Errorf("%w: backup scope is required", envelope.ErrScopeMismatch)
	}
	items := make([]StateRecord, 0, len(records))
	for _, rec := range records {
		if err := state.ValidateKey(rec.Namespace, rec.Key); err != nil {
			return fmt.Errorf("backup: invalid state record: %w", err)
		}
		items = append(items, rec.Clone())
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Key < items[j].Key
	})
	for i, rec := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		core := stateCore{
			Namespace: rec.Namespace,
			Key:       rec.Key,
			Value:     state.CloneValue(rec.Value),
			ExpiresAt: rec.ExpiresAt,
		}
		if err := writeRecordLine(w, scope, keyring, core, stateLine{
			Schema:    0,
			Namespace: rec.Namespace,
			Key:       rec.Key,
			Value:     state.CloneValue(rec.Value),
			ExpiresAt: rec.ExpiresAt,
		}); err != nil {
			return fmt.Errorf("backup: encode state record %d: %w", i, err)
		}
	}
	return nil
}

// EncodeMediaFiles 把媒体文件编码为 media-jsonl/v1 payload（可选信封加密）。
//
// 每个文件按固定块大小拆分为多条记录（schema 2 明文块 / schema 3 加密块），
// 单条记录大小和内存开销有界；解码时校验块顺序、块哈希与整文件哈希（#922）。
// 组件 manifest 的 Records 仍表示逻辑媒体文件数。
func EncodeMediaFiles(ctx context.Context, w io.Writer, scope string, keyring *envelope.Keyring, files []MediaFile) error {
	if w == nil {
		return errors.New("backup: writer is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if keyring != nil && strings.TrimSpace(scope) == "" {
		return fmt.Errorf("%w: backup scope is required", envelope.ErrScopeMismatch)
	}
	items := make([]MediaFile, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if err := ValidateRelativePath(file.Path); err != nil {
			return err
		}
		if _, dup := seen[file.Path]; dup {
			return fmt.Errorf("%w: duplicate media path %q", ErrCorrupt, file.Path)
		}
		seen[file.Path] = struct{}{}
		// 不复制 Data：编码按块流式读取，避免整文件额外副本（#922）。
		items = append(items, MediaFile{Path: file.Path, Data: file.Data, Mode: normalizeMediaMode(file.Mode)})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	var workspace []byte
	if len(items) > 0 {
		workspace = make([]byte, mediaChunkBytes)
	}
	for i, file := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := encodeMediaStream(ctx, w, scope, keyring, file.Path, file.Mode, bytes.NewReader(file.Data), workspace); err != nil {
			return fmt.Errorf("backup: encode media record %d: %w", i, err)
		}
	}
	return nil
}

func writeRecordLine(w io.Writer, scope string, keyring *envelope.Keyring, core, plain any) error {
	if keyring == nil {
		raw, err := jsonx.Marshal(plain)
		if err != nil {
			return err
		}
		return writeFullLine(w, raw)
	}
	plainRaw, err := jsonx.Marshal(core)
	if err != nil {
		return err
	}
	sealed, err := keyring.Seal(scope, plainRaw)
	if err != nil {
		return err
	}
	line := sealedLine{
		Schema: 1,
		Sealed: base64.StdEncoding.EncodeToString(sealed),
	}
	raw, err := jsonx.Marshal(line)
	if err != nil {
		return err
	}
	return writeFullLine(w, raw)
}

func writeFullLine(w io.Writer, raw []byte) error {
	if _, err := w.Write(raw); err != nil {
		return err
	}
	_, err := w.Write([]byte{'\n'})
	return err
}

type payloadSink struct {
	onState func(Component, StateRecord) error
	onMedia func(Component, MediaFile) error
}

func decodePayload(br *bufio.Reader, comp Component, opts VerifyOptions, sink payloadSink) (int, error) {
	maxLine := opts.MaxLineBytes
	if maxLine <= 0 {
		maxLine = DefaultMaxLineBytes
	}
	if comp.Encryption != nil {
		if opts.Keyring == nil {
			return 0, fmt.Errorf("%w: component %s is encrypted but no key material/keyring is configured", envelope.ErrNoKey, comp.ID)
		}
	} else if opts.RejectPlaintext {
		return 0, fmt.Errorf("%w: component %s is plaintext and plaintext archives are rejected by policy", envelope.ErrPlaintext, comp.ID)
	}
	count := 0
	lineNo := 0
	seen := make(map[string]struct{})
	media := newMediaAssembler()
	for {
		line, _, err := readBoundedLine(br, maxLine)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if errors.Is(err, ErrRecordTooLarge) {
				return count, fmt.Errorf("backup: component %s line %d: %w", comp.ID, lineNo+1, err)
			}
			return count, fmt.Errorf("%w: component %s read payload: %v", ErrCorrupt, comp.ID, err)
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		lineNo++
		var probe struct {
			Schema int `json:"schema"`
		}
		if err := jsonx.Unmarshal(line, &probe); err != nil {
			return count, fmt.Errorf("%w: component %s line %d: invalid JSON", ErrCorrupt, comp.ID, lineNo)
		}
		var coreRaw []byte
		switch probe.Schema {
		case mediaSchemaLegacyPlain, mediaSchemaChunkPlain:
			if comp.Encryption != nil {
				return count, fmt.Errorf("%w: component %s line %d: plaintext record in encrypted component", ErrCorrupt, comp.ID, lineNo)
			}
			if probe.Schema == mediaSchemaChunkPlain && comp.Format != MediaPayloadFormat {
				return count, fmt.Errorf("%w: component %s line %d: unsupported record schema %d", ErrCorrupt, comp.ID, lineNo, probe.Schema)
			}
			coreRaw = nil
		case mediaSchemaLegacySealed, mediaSchemaChunkSealed:
			if comp.Encryption == nil {
				return count, fmt.Errorf("%w: component %s line %d: encrypted record in plaintext component", ErrCorrupt, comp.ID, lineNo)
			}
			if probe.Schema == mediaSchemaChunkSealed && comp.Format != MediaPayloadFormat {
				return count, fmt.Errorf("%w: component %s line %d: unsupported record schema %d", ErrCorrupt, comp.ID, lineNo, probe.Schema)
			}
			plain, err := openSealedRecord(comp, line, lineNo, opts)
			if err != nil {
				return count, err
			}
			coreRaw = plain
		default:
			return count, fmt.Errorf("%w: component %s line %d: unsupported record schema %d", ErrCorrupt, comp.ID, lineNo, probe.Schema)
		}
		switch comp.Format {
		case StatePayloadFormat:
			var (
				ns, key string
				value   []byte
				expires *time.Time
			)
			if coreRaw == nil {
				var row stateLine
				if err := jsonx.Unmarshal(line, &row); err != nil || row.Schema != 0 {
					return count, fmt.Errorf("%w: component %s line %d: malformed state record", ErrCorrupt, comp.ID, lineNo)
				}
				if row.Namespace == "" || row.Key == "" {
					return count, fmt.Errorf("%w: component %s line %d: empty namespace/key", ErrCorrupt, comp.ID, lineNo)
				}
				ns, key, value, expires = row.Namespace, row.Key, row.Value, row.ExpiresAt
			} else {
				var row stateCore
				if err := jsonx.Unmarshal(coreRaw, &row); err != nil || row.Namespace == "" || row.Key == "" {
					return count, fmt.Errorf("%w: component %s line %d: malformed state record", ErrCorrupt, comp.ID, lineNo)
				}
				ns, key, value, expires = row.Namespace, row.Key, row.Value, row.ExpiresAt
			}
			if err := state.ValidateKey(ns, key); err != nil {
				return count, fmt.Errorf("%w: component %s line %d: %v", ErrCorrupt, comp.ID, lineNo, err)
			}
			if comp.Kind == KindPluginScope {
				if !ValidPluginScopeNamespace(ns) {
					return count, fmt.Errorf("%w: component %s line %d: record namespace %q is outside node/cluster plugin scope",
						ErrScopeViolation, comp.ID, lineNo, ns)
				}
			} else if !strings.HasPrefix(ns, comp.Account+"/") {
				// 所有账号状态记录必须位于组件账号作用域内（账号前缀 + "/"）；
				// 未列在 manifest.Accounts 中的任意第三方 namespace 也必须拒绝（#535）。
				return count, fmt.Errorf("%w: component %s line %d: record namespace %q is outside component account scope %q",
					ErrScopeViolation, comp.ID, lineNo, ns, comp.Account)
			}
			if _, dup := seen[ns+"\x00"+key]; dup {
				return count, fmt.Errorf("%w: component %s line %d: duplicate record %s/%s", ErrCorrupt, comp.ID, lineNo, ns, key)
			}
			seen[ns+"\x00"+key] = struct{}{}
			rec := StateRecord{Namespace: ns, Key: key, Value: state.CloneValue(value)}
			if err := schema.Check(ns, key, rec.Value); err != nil {
				return count, fmt.Errorf("backup: component %s line %d: %s/%s: %w", comp.ID, lineNo, ns, key, err)
			}
			if expires != nil {
				t := expires.UTC()
				rec.ExpiresAt = &t
			}
			if sink.onState != nil {
				if err := sink.onState(comp, rec); err != nil {
					return count, err
				}
			}
			count++
		case MediaPayloadFormat:
			completeLegacy := func(path string, data []byte, mode uint32) error {
				if err := ValidateRelativePath(path); err != nil {
					return fmt.Errorf("%w: component %s line %d: %v", ErrUnsafePath, comp.ID, lineNo, err)
				}
				if _, dup := seen[path]; dup {
					return fmt.Errorf("%w: component %s line %d: duplicate media path %q", ErrCorrupt, comp.ID, lineNo, path)
				}
				if media.hasInProgress(path) {
					return fmt.Errorf("%w: component %s line %d: duplicate media path %q", ErrCorrupt, comp.ID, lineNo, path)
				}
				seen[path] = struct{}{}
				mode = normalizeMediaMode(mode)
				if sink.onMedia != nil {
					if data == nil {
						data = []byte{}
					}
					if err := sink.onMedia(comp, MediaFile{Path: path, Data: data, Mode: mode}); err != nil {
						return err
					}
				}
				count++
				return nil
			}
			switch probe.Schema {
			case mediaSchemaLegacyPlain:
				var row mediaLine
				if err := jsonx.Unmarshal(line, &row); err != nil || row.Schema != 0 {
					return count, fmt.Errorf("%w: component %s line %d: malformed media record", ErrCorrupt, comp.ID, lineNo)
				}
				if err := completeLegacy(row.Path, row.Data, row.Mode); err != nil {
					return count, err
				}
			case mediaSchemaLegacySealed:
				var row mediaCore
				if err := jsonx.Unmarshal(coreRaw, &row); err != nil {
					return count, fmt.Errorf("%w: component %s line %d: malformed media record", ErrCorrupt, comp.ID, lineNo)
				}
				if err := completeLegacy(row.Path, row.Data, row.Mode); err != nil {
					return count, err
				}
			case mediaSchemaChunkPlain:
				var row mediaChunkLine
				if err := jsonx.Unmarshal(line, &row); err != nil || row.Schema != mediaSchemaChunkPlain {
					return count, fmt.Errorf("%w: component %s line %d: malformed media chunk record", ErrCorrupt, comp.ID, lineNo)
				}
				completed, err := media.acceptChunk(comp, lineNo, mediaChunkMeta{
					Path:        row.Path,
					Mode:        row.Mode,
					Index:       row.Index,
					Final:       row.Final,
					Size:        row.Size,
					SHA256:      row.SHA256,
					ChunkSHA256: row.ChunkSHA256,
				}, row.Data, seen, sink)
				if err != nil {
					return count, err
				}
				if completed {
					count++
				}
			case mediaSchemaChunkSealed:
				meta, data, err := decodeMediaChunkFrame(coreRaw)
				if err != nil {
					return count, fmt.Errorf("%w: component %s line %d: malformed media chunk frame: %v", ErrCorrupt, comp.ID, lineNo, err)
				}
				completed, err := media.acceptChunk(comp, lineNo, meta, data, seen, sink)
				if err != nil {
					return count, err
				}
				if completed {
					count++
				}
			}
		default:
			return count, fmt.Errorf("%w: component %s has unsupported format %q", ErrInvalidComponent, comp.ID, comp.Format)
		}
	}
	if comp.Format == MediaPayloadFormat {
		if err := media.ensureComplete(comp); err != nil {
			return count, err
		}
	}
	return count, nil
}

func openSealedRecord(comp Component, line []byte, lineNo int, opts VerifyOptions) ([]byte, error) {
	var sealed sealedLine
	if err := jsonx.Unmarshal(line, &sealed); err != nil || sealed.Sealed == "" {
		return nil, fmt.Errorf("%w: component %s line %d: malformed encrypted record", ErrCorrupt, comp.ID, lineNo)
	}
	blob, err := base64.StdEncoding.DecodeString(sealed.Sealed)
	if err != nil {
		return nil, fmt.Errorf("%w: component %s line %d: invalid base64 ciphertext", ErrCorrupt, comp.ID, lineNo)
	}
	keyID, err := envelope.HeaderKeyID(blob)
	if err != nil {
		return nil, fmt.Errorf("backup: component %s line %d: %w", comp.ID, lineNo, err)
	}
	if len(comp.Encryption.KeyIDs) > 0 && !containsString(comp.Encryption.KeyIDs, keyID) {
		return nil, fmt.Errorf("%w: component %s line %d: key id %q does not match manifest encryption metadata", ErrCorrupt, comp.ID, lineNo, keyID)
	}
	plain, err := opts.Keyring.Open(comp.Encryption.Scope, blob)
	if err != nil {
		return nil, fmt.Errorf("backup: component %s line %d: decrypt: %w", comp.ID, lineNo, err)
	}
	return plain, nil
}

func readBoundedLine(br *bufio.Reader, max int) ([]byte, bool, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		buf = append(buf, chunk...)
		if max > 0 && len(buf) > max {
			return nil, false, ErrRecordTooLarge
		}
		switch err {
		case nil:
			return buf, false, nil
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			if len(buf) == 0 {
				return nil, true, io.EOF
			}
			return buf, true, nil
		default:
			return nil, false, err
		}
	}
}

func containsString(list []string, value string) bool {
	return slices.Contains(list, value)
}
