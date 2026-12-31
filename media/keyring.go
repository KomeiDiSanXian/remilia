package media

// keyring.go 提供媒体静态加密的多 key 支持（#583）。
//
// 新格式（RMEDIAC2）在密文头携带 key id：新写入使用 keyring 的 active key，
// 历史对象按头部 key id 从保留的 keyring 中选择解密密钥；RMEDIAC1 单密钥
// 历史格式继续可读（由 legacy encrypt_key 或 key id "legacy" 解密）。移除旧
// key 后读取旧对象返回 typed ErrUnknownKey，提示保留旧 key 或执行 rekey。

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// LegacyKeyID 是历史单密钥 media.encrypt_key 对应的默认 key id。
	LegacyKeyID = "legacy"
	// maxMediaKeyIDLen 限制密文头内 key id 长度，避免畸形头部无限读取。
	maxMediaKeyIDLen = 128
	mediaKeyNonceLen = 12
)

var (
	// ErrUnknownKey 表示密文引用的 key id 不在当前 keyring 中（例如旧 key 已移除）。
	ErrUnknownKey = errors.New("media: object encryption key id is not configured")
	// ErrWrongKey 表示 key id 存在但密钥材料不匹配或密文损坏，认证解密失败。
	ErrWrongKey = errors.New("media: object encryption key mismatch or corrupt ciphertext")
)

// EncryptionKey 是带 id 的媒体加密密钥（16/24/32 字节）。
type EncryptionKey struct {
	ID       string
	Material []byte
}

// Keyring 是不可变的媒体加密 key 集合；写入使用 active key。
type Keyring struct {
	active string
	keys   map[string][]byte
}

// ValidateKeyID 校验 key id：非空、去除首尾空白后不变、长度受限且不含空白/控制字符。
func ValidateKeyID(id string) error {
	if id == "" {
		return errors.New("media: encryption key id is required")
	}
	if strings.TrimSpace(id) != id {
		return fmt.Errorf("media: encryption key id %q must not have surrounding whitespace", id)
	}
	if len(id) > maxMediaKeyIDLen {
		return fmt.Errorf("media: encryption key id is too long (max %d bytes)", maxMediaKeyIDLen)
	}
	if !utf8.ValidString(id) {
		return errors.New("media: encryption key id must be valid UTF-8")
	}
	for _, r := range id {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("media: encryption key id %q must not contain whitespace or control characters", id)
		}
	}
	return nil
}

// NewKeyring 构造 Keyring；activeID 必须存在，密钥长度必须为 16/24/32 字节。
func NewKeyring(activeID string, keys ...EncryptionKey) (*Keyring, error) {
	if err := ValidateKeyID(activeID); err != nil {
		return nil, fmt.Errorf("%w: active %v", ErrInvalidConfig, err)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: at least one encryption key is required", ErrInvalidConfig)
	}
	ring := &Keyring{active: activeID, keys: make(map[string][]byte, len(keys))}
	for _, key := range keys {
		if err := ValidateKeyID(key.ID); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
		if _, dup := ring.keys[key.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate encryption key id %q", ErrInvalidConfig, key.ID)
		}
		if _, ok := keyLengthOK(len(key.Material)); !ok {
			return nil, fmt.Errorf("%w: encryption key %q must be 16, 24 or 32 bytes", ErrInvalidConfig, key.ID)
		}
		ring.keys[key.ID] = append([]byte(nil), key.Material...)
	}
	if _, ok := ring.keys[activeID]; !ok {
		return nil, fmt.Errorf("%w: active encryption key id %q is not present in keys", ErrInvalidConfig, activeID)
	}
	return ring, nil
}

// ActiveKeyID 返回新写入使用的 key id。
func (k *Keyring) ActiveKeyID() string {
	if k == nil {
		return ""
	}
	return k.active
}

// KeyIDs 返回排序后的 key id 列表。
func (k *Keyring) KeyIDs() []string {
	if k == nil {
		return nil
	}
	out := make([]string, 0, len(k.keys))
	for id := range k.keys {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// HasKey 报告 key id 是否存在。
func (k *Keyring) HasKey(id string) bool {
	if k == nil {
		return false
	}
	_, ok := k.keys[id]
	return ok
}

func (k *Keyring) keyMaterial(id string) ([]byte, bool) {
	if k == nil {
		return nil, false
	}
	material, ok := k.keys[id]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), material...), true
}

// objectCrypto 是单个 store 实例的不可变加密配置快照。
type objectCrypto struct {
	ring      *Keyring
	legacyKey []byte
	activeID  string
}

func newObjectCrypto(cfg Config) (objectCrypto, error) {
	if len(cfg.EncryptKey) != 0 {
		if _, ok := keyLengthOK(len(cfg.EncryptKey)); !ok {
			return objectCrypto{}, fmt.Errorf("media: encrypt key must be 16, 24 or 32 bytes, got %d", len(cfg.EncryptKey))
		}
	}
	crypto := objectCrypto{
		ring:      cfg.Keyring,
		legacyKey: append([]byte(nil), cfg.EncryptKey...),
	}
	switch {
	case crypto.ring != nil && crypto.ring.active != "":
		// 验证 keyring 内部一致性，防止外部构造空字段对象。
		if _, ok := crypto.ring.keyMaterial(crypto.ring.active); !ok {
			return objectCrypto{}, fmt.Errorf("%w: active encryption key id %q is not present in keys", ErrInvalidConfig, crypto.ring.active)
		}
		if len(crypto.ring.keys) == 0 {
			return objectCrypto{}, fmt.Errorf("%w: keyring has no encryption keys", ErrInvalidConfig)
		}
		crypto.activeID = crypto.ring.active
	case len(crypto.legacyKey) != 0:
		crypto.activeID = LegacyKeyID
	}
	return crypto, nil
}

func (c objectCrypto) enabled() bool {
	return c.ring != nil || len(c.legacyKey) != 0
}

func (c objectCrypto) activeKeyID() string { return c.activeID }

func (c objectCrypto) keyIDs() []string {
	if c.ring != nil {
		return c.ring.KeyIDs()
	}
	if len(c.legacyKey) != 0 {
		return []string{LegacyKeyID}
	}
	return nil
}

func (c objectCrypto) hasKey(id string) bool {
	if c.ring != nil && c.ring.HasKey(id) {
		return true
	}
	return id == LegacyKeyID && len(c.legacyKey) != 0
}

// encrypt 按当前模式加密：keyring 模式写 RMEDIAC2 active key id；仅配置
// legacy encrypt_key 时保持 RMEDIAC1 兼容格式。未配置加密时原样返回。
func (c objectCrypto) encrypt(plain []byte) ([]byte, error) {
	if c.ring != nil {
		return encryptDataV2(c.ring, plain)
	}
	if len(c.legacyKey) != 0 {
		return encryptData(c.legacyKey, plain)
	}
	return escapePlaintext(plain), nil
}

// escapePlaintext 转义以保留 magic 开头的明文（#906）。
//
// 未启用加密时，RMEDIAC1/RMEDIAC2 是密文前缀，RMEDIAP1 是明文转义前缀；
// 明文若命中任一前缀则加 RMEDIAP1 前缀保存，读取时仅剥离一层，因此任意字节
// 都可无损往返且与密文无歧义。
func escapePlaintext(plain []byte) []byte {
	if !bytes.HasPrefix(plain, encryptMagic) &&
		!bytes.HasPrefix(plain, encryptMagicV2) &&
		!bytes.HasPrefix(plain, plaintextEscapeMagic) {
		return plain
	}
	out := make([]byte, 0, len(plaintextEscapeMagic)+len(plain))
	out = append(out, plaintextEscapeMagic...)
	out = append(out, plain...)
	return out
}

// unescapePlaintext 剥离一层明文转义前缀；不递归剥离，保留原始内容。
func unescapePlaintext(raw []byte) []byte {
	if bytes.HasPrefix(raw, plaintextEscapeMagic) {
		return raw[len(plaintextEscapeMagic):]
	}
	return raw
}

// errHashMismatch 标记解码后内容与内容寻址 hash 不一致（#906）。
var errHashMismatch = errors.New("content hash mismatch")

// decodeAndVerify 解码 at-rest 字节并校验明文 sha256，返回内容与格式分类（#906）。
//
// 兼容修复前已落盘的魔数前缀明文：若原始字节本身的 sha256 等于期望 hash，
// 说明它本来就是明文（例如旧版未转义写入的 RMEDIAC1/RMEDIAC2 内容），直接返回
// 原始字节而不是当作密文报错。真实密文的 hash(原始字节) 不会等于明文 hash，
// 因此不会削弱加密对象的 ErrNoKey/ErrUnknownKey 语义。
func (c objectCrypto) decodeAndVerify(raw []byte, expectedHash string) ([]byte, rawEncryptionClass, error) {
	cls, clsErr := c.classifyRaw(raw)
	if clsErr != nil {
		if HashBytes(raw) == expectedHash {
			return raw, rawEncryptionClass{kind: "plaintext"}, nil
		}
		return nil, cls, clsErr
	}
	plain, decErr := c.decrypt(raw)
	if decErr != nil {
		if HashBytes(raw) == expectedHash {
			return raw, rawEncryptionClass{kind: "plaintext"}, nil
		}
		return nil, cls, decErr
	}
	if HashBytes(plain) != expectedHash {
		if HashBytes(raw) == expectedHash {
			return raw, rawEncryptionClass{kind: "plaintext"}, nil
		}
		return nil, cls, fmt.Errorf("%w: %w", ErrCorrupt, errHashMismatch)
	}
	return plain, cls, nil
}

// decrypt 读取明文/RMEDIAC1/RMEDIAC2；错误保留 typed sentinel 且不含密钥材料。
func (c objectCrypto) decrypt(raw []byte) ([]byte, error) {
	if bytes.HasPrefix(raw, encryptMagicV2) {
		return c.decryptV2(raw)
	}
	if bytes.HasPrefix(raw, encryptMagic) {
		return c.decryptV1(raw)
	}
	if bytes.HasPrefix(raw, plaintextEscapeMagic) {
		return unescapePlaintext(raw), nil
	}
	return raw, nil
}

func (c objectCrypto) decryptV1(raw []byte) ([]byte, error) {
	key := c.legacyKey
	if len(key) == 0 && c.ring != nil {
		if material, ok := c.ring.keyMaterial(LegacyKeyID); ok {
			key = material
		}
	}
	if len(key) == 0 {
		if c.ring == nil {
			return nil, ErrNoKey
		}
		return nil, fmt.Errorf("%w: legacy encryption key %q was removed; retain it or run remilia media rekey", ErrUnknownKey, LegacyKeyID)
	}
	plain, err := decryptData(key, raw)
	if err != nil {
		return nil, err
	}
	return plain, nil
}

func (c objectCrypto) decryptV2(raw []byte) ([]byte, error) {
	keyID, nonce, ciphertext, prefix, err := parseV2Envelope(raw)
	if err != nil {
		return nil, err
	}
	if !c.enabled() {
		return nil, ErrNoKey
	}
	material, ok := c.keyMaterial(keyID)
	if !ok {
		return nil, fmt.Errorf("%w: key id %q; retain the old key or run remilia media rekey", ErrUnknownKey, keyID)
	}
	block, err := aes.NewCipher(material)
	if err != nil {
		return nil, fmt.Errorf("%w: media: decrypt object: %w", ErrCorrupt, err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("%w: media: decrypt object: %w", ErrCorrupt, err)
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, prefix)
	if err != nil {
		return nil, fmt.Errorf("%w: media: decrypt object: %w", ErrWrongKey, err)
	}
	if plain == nil {
		plain = []byte{}
	}
	return plain, nil
}

func (c objectCrypto) keyMaterial(id string) ([]byte, bool) {
	if c.ring != nil {
		if material, ok := c.ring.keyMaterial(id); ok {
			return material, true
		}
	}
	if id == LegacyKeyID && len(c.legacyKey) != 0 {
		return append([]byte(nil), c.legacyKey...), true
	}
	return nil, false
}

var encryptMagicV2 = []byte("RMEDIAC2")

// encryptDataV2 使用 active key 加密为 magic|keyIDLen|keyID|nonce|ciphertext，
// 头部作为 AAD 参与认证。
func encryptDataV2(ring *Keyring, plain []byte) ([]byte, error) {
	active := ring.ActiveKeyID()
	material, ok := ring.keyMaterial(active)
	if !ok {
		return nil, ErrNoKey
	}
	if err := ValidateKeyID(active); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	block, err := aes.NewCipher(material)
	if err != nil {
		return nil, fmt.Errorf("media: encrypt object: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("media: encrypt object: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	keyID := []byte(active)
	prefix := make([]byte, 0, len(encryptMagicV2)+2+len(keyID))
	prefix = append(prefix, encryptMagicV2...)
	prefix = binary.BigEndian.AppendUint16(prefix, uint16(len(keyID)))
	prefix = append(prefix, keyID...)
	out := make([]byte, 0, len(prefix)+len(nonce)+len(plain)+gcm.Overhead())
	out = append(out, prefix...)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plain, prefix)
	return out, nil
}

func parseV2Envelope(raw []byte) (keyID string, nonce, ciphertext, prefix []byte, err error) {
	rest := raw[len(encryptMagicV2):]
	if len(rest) < 2 {
		return "", nil, nil, nil, fmt.Errorf("%w: encrypted object is truncated", ErrCorrupt)
	}
	keyIDLen := int(binary.BigEndian.Uint16(rest[:2]))
	rest = rest[2:]
	if keyIDLen <= 0 || keyIDLen > maxMediaKeyIDLen || len(rest) < keyIDLen {
		return "", nil, nil, nil, fmt.Errorf("%w: encrypted object has invalid key id header", ErrCorrupt)
	}
	rawKeyID := rest[:keyIDLen]
	rest = rest[keyIDLen:]
	if err := ValidateKeyID(string(rawKeyID)); err != nil {
		return "", nil, nil, nil, fmt.Errorf("%w: encrypted object has invalid key id header", ErrCorrupt)
	}
	if len(rest) < mediaKeyNonceLen+16 {
		return "", nil, nil, nil, fmt.Errorf("%w: encrypted object is truncated", ErrCorrupt)
	}
	prefixLen := len(encryptMagicV2) + 2 + keyIDLen
	prefix = raw[:prefixLen]
	nonce = rest[:mediaKeyNonceLen]
	ciphertext = rest[mediaKeyNonceLen:]
	return string(rawKeyID), nonce, ciphertext, prefix, nil
}

type rawEncryptionClass struct {
	kind      string // plaintext | legacy | keyed
	keyID     string
	encrypted bool
}

func (c objectCrypto) classifyRaw(raw []byte) (rawEncryptionClass, error) {
	switch {
	case bytes.HasPrefix(raw, encryptMagicV2):
		keyID, _, _, _, err := parseV2Envelope(raw)
		if err != nil {
			return rawEncryptionClass{}, err
		}
		return rawEncryptionClass{kind: "keyed", keyID: keyID, encrypted: true}, nil
	case bytes.HasPrefix(raw, encryptMagic):
		return rawEncryptionClass{kind: "legacy", keyID: LegacyKeyID, encrypted: true}, nil
	case bytes.HasPrefix(raw, plaintextEscapeMagic):
		return rawEncryptionClass{kind: "plaintext"}, nil
	default:
		return rawEncryptionClass{kind: "plaintext"}, nil
	}
}
