// Package envelope 提供可选的静态数据信封加密原语（#429）。
//
// 设计：
//   - AES-256-GCM 认证加密，密钥由主密钥经 HMAC-SHA256 KDF 按 key id 与 scope
//     （账号/审计/备份作用域）派生，跨账号密文不可互解；
//   - 头部携带版本、key id、scope、密钥指纹与 nonce；整个头部纳入 AAD；
//   - Keyring 支持多 key id：新写入使用 active key，旧密文可用保留的旧 key 解密，
//     从而支持轮换；错误均为类型化哨兵，不包含明文或密钥材料。
package envelope

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

// 类型化错误。
var (
	// ErrInvalidKey 表示密钥材料/配置非法。
	ErrInvalidKey = errors.New("secret/envelope: invalid key")
	// ErrNoKey 表示没有可用 active key。
	ErrNoKey = errors.New("secret/envelope: no active key")
	// ErrUnknownKey 表示密文引用的 key id 不在 keyring 中。
	ErrUnknownKey = errors.New("secret/envelope: unknown key id")
	// ErrWrongKey 表示 key id 存在但密钥材料不匹配。
	ErrWrongKey = errors.New("secret/envelope: wrong key")
	// ErrCorrupt 表示密文头部/认证标签损坏。
	ErrCorrupt = errors.New("secret/envelope: corrupt ciphertext")
	// ErrScopeMismatch 表示密文作用域与请求作用域不一致。
	ErrScopeMismatch = errors.New("secret/envelope: scope mismatch")
	// ErrPlaintext 表示遇到未加密记录且策略不允许明文。
	ErrPlaintext = errors.New("secret/envelope: plaintext not allowed")
)

var (
	magic      = []byte("REMILIA-SEAL-V1\n")
	maxHeader  = 4096
	keySizes   = map[int]struct{}{16: {}, 24: {}, 32: {}}
	nonceBytes = 12
)

// Key 是一把带 id 的主密钥。
type Key struct {
	ID       string
	Material []byte
}

// Keyring 是不可变的多 key 集合；写入使用 active key。
type Keyring struct {
	active string
	keys   map[string][]byte
}

// NewKeyring 构造 Keyring；activeID 必须存在，密钥长度必须为 16/24/32 字节。
func NewKeyring(activeID string, keys ...Key) (*Keyring, error) {
	activeID = strings.TrimSpace(activeID)
	if activeID == "" {
		return nil, fmt.Errorf("%w: active key id is required", ErrInvalidKey)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: at least one encryption key is required", ErrInvalidKey)
	}
	ring := &Keyring{active: activeID, keys: make(map[string][]byte, len(keys))}
	for _, key := range keys {
		id := strings.TrimSpace(key.ID)
		if id == "" {
			return nil, fmt.Errorf("%w: key id is required", ErrInvalidKey)
		}
		if _, dup := ring.keys[id]; dup {
			return nil, fmt.Errorf("%w: duplicate key id %q", ErrInvalidKey, id)
		}
		if _, ok := keySizes[len(key.Material)]; !ok {
			return nil, fmt.Errorf("%w: key %q must be 16, 24 or 32 bytes", ErrInvalidKey, id)
		}
		ring.keys[id] = append([]byte(nil), key.Material...)
	}
	if _, ok := ring.keys[activeID]; !ok {
		return nil, fmt.Errorf("%w: active key id %q is not present in keys", ErrInvalidKey, activeID)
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

// DecodeKey 解析密钥配置为 16/24/32 字节密钥材料（#604）；错误不包含密钥文本。
//
// 支持显式前缀 hex:、base64:、raw:（大小写不敏感）。无前缀时按确定性顺序解析：
//  1. 合法 hex 且解码后为 16/24/32 字节；
//  2. 合法 base64（标准/Raw/URL）且解码后为 16/24/32 字节；
//  3. 恰好 16/24/32 字节的字面原文（仅在不是合法 hex/base64 密钥时）。
//
// 因此 32 位十六进制字符串按 16 字节 hex 解析；32 位 base64 字母表字符串按
// 24 字节 base64 解析，若需表示字面原文（含 32 字节纯字母数字密钥）必须加
// raw: 前缀，若需把纯 hex 文本按 base64 解析必须加 base64: 前缀。
func DecodeKey(encoded string) ([]byte, error) {
	s := strings.TrimSpace(encoded)
	if s == "" {
		return nil, fmt.Errorf("%w: key material is empty", ErrInvalidKey)
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "hex:") {
		key, err := hex.DecodeString(strings.TrimSpace(s[len("hex:"):]))
		if err != nil {
			return nil, fmt.Errorf("%w: key is not valid hex", ErrInvalidKey)
		}
		return validateKeyMaterial(key)
	}
	if strings.HasPrefix(lower, "base64:") {
		return decodeBase64Key(s[len("base64:"):])
	}
	if strings.HasPrefix(lower, "raw:") {
		return validateKeyMaterial([]byte(s[len("raw:"):]))
	}
	if key, err := hex.DecodeString(s); err == nil {
		if _, ok := keySizes[len(key)]; ok {
			return key, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if key, err := enc.DecodeString(s); err == nil {
			if _, ok := keySizes[len(key)]; ok {
				return key, nil
			}
		}
	}
	if _, ok := keySizes[len(s)]; ok {
		return []byte(s), nil
	}
	return nil, fmt.Errorf("%w: key must be hex/base64/raw with 16, 24 or 32 bytes (use hex:/base64:/raw: prefix when ambiguous)", ErrInvalidKey)
}

func decodeBase64Key(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if key, err := enc.DecodeString(strings.TrimSpace(s)); err == nil {
			return validateKeyMaterial(key)
		}
	}
	return nil, fmt.Errorf("%w: key is not valid base64", ErrInvalidKey)
}

func validateKeyMaterial(key []byte) ([]byte, error) {
	if _, ok := keySizes[len(key)]; !ok {
		return nil, fmt.Errorf("%w: decoded key must be 16, 24 or 32 bytes", ErrInvalidKey)
	}
	return key, nil
}

// IsSealed 报告字节是否以信封魔数开头。
func IsSealed(blob []byte) bool { return bytes.HasPrefix(blob, magic) }

type header struct {
	Version     int    `json:"v"`
	KeyID       string `json:"key_id"`
	Scope       string `json:"scope"`
	Fingerprint string `json:"fp"`
	Nonce       string `json:"nonce"`
}

// Seal 使用 active key 与给定 scope 加密明文；输出可直接持久化。
func (k *Keyring) Seal(scope string, plaintext []byte) ([]byte, error) {
	if k == nil {
		return nil, ErrNoKey
	}
	if strings.TrimSpace(scope) == "" {
		return nil, fmt.Errorf("%w: scope is required", ErrScopeMismatch)
	}
	master, ok := k.keys[k.active]
	if !ok {
		return nil, ErrNoKey
	}
	derived := deriveKey(master, k.active, scope)
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, fmt.Errorf("%w: cipher init failed", ErrInvalidKey)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("%w: gcm init failed", ErrInvalidKey)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("%w: nonce generation failed", ErrInvalidKey)
	}
	hdr := header{
		Version:     1,
		KeyID:       k.active,
		Scope:       scope,
		Fingerprint: fingerprint(derived, k.active, scope),
		Nonce:       base64.RawStdEncoding.EncodeToString(nonce),
	}
	rawHeader, err := jsonx.Marshal(hdr)
	if err != nil {
		return nil, fmt.Errorf("%w: header encode failed", ErrInvalidKey)
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(rawHeader)))
	prefix := make([]byte, 0, len(magic)+4+len(rawHeader))
	prefix = append(prefix, magic...)
	prefix = append(prefix, lenBuf[:]...)
	prefix = append(prefix, rawHeader...)
	ciphertext := gcm.Seal(nil, nonce, plaintext, prefix)
	out := make([]byte, 0, len(prefix)+len(ciphertext))
	out = append(out, prefix...)
	out = append(out, ciphertext...)
	return out, nil
}

// Open 使用给定 scope 解密并验证密文；错误为类型化哨兵。
func (k *Keyring) Open(scope string, blob []byte) ([]byte, error) {
	if strings.TrimSpace(scope) == "" {
		return nil, fmt.Errorf("%w: scope is required", ErrScopeMismatch)
	}
	hdr, prefix, ciphertext, err := parseBlob(blob)
	if err != nil {
		return nil, err
	}
	if hdr.Scope != scope {
		return nil, ErrScopeMismatch
	}
	if k == nil {
		return nil, ErrNoKey
	}
	master, ok := k.keys[hdr.KeyID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownKey, hdr.KeyID)
	}
	derived := deriveKey(master, hdr.KeyID, scope)
	wantFP := fingerprint(derived, hdr.KeyID, scope)
	if subtle.ConstantTimeCompare([]byte(wantFP), []byte(hdr.Fingerprint)) != 1 {
		return nil, fmt.Errorf("%w: %s", ErrWrongKey, hdr.KeyID)
	}
	nonce, err := base64.RawStdEncoding.DecodeString(hdr.Nonce)
	if err != nil || len(nonce) != nonceBytes {
		return nil, ErrCorrupt
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, ErrCorrupt
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, nonceBytes)
	if err != nil {
		return nil, ErrCorrupt
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, prefix)
	if err != nil {
		return nil, ErrCorrupt
	}
	if plain == nil {
		plain = []byte{}
	}
	return plain, nil
}

// HeaderKeyID 返回密文头部的 key id；非信封数据返回 ErrCorrupt。
func HeaderKeyID(blob []byte) (string, error) {
	hdr, _, _, err := parseBlob(blob)
	if err != nil {
		return "", err
	}
	return hdr.KeyID, nil
}

// HeaderScope 返回密文头部绑定的作用域；非信封数据返回 ErrCorrupt。
func HeaderScope(blob []byte) (string, error) {
	hdr, _, _, err := parseBlob(blob)
	if err != nil {
		return "", err
	}
	return hdr.Scope, nil
}

// ActiveOnly 返回仅保留 active key 的新 Keyring。
//
// 用于轮换后的严格验证：只有使用 active key 写入的密文可以解密，
// 旧 key 密文会返回 ErrUnknownKey，从而确认数据面已完成迁移。
func (k *Keyring) ActiveOnly() *Keyring {
	if k == nil {
		return nil
	}
	material, ok := k.keys[k.active]
	if !ok {
		return nil
	}
	return &Keyring{
		active: k.active,
		keys: map[string][]byte{
			k.active: append([]byte(nil), material...),
		},
	}
}

func parseBlob(blob []byte) (header, []byte, []byte, error) {
	var hdr header
	if !bytes.HasPrefix(blob, magic) {
		return hdr, nil, nil, ErrCorrupt
	}
	rest := blob[len(magic):]
	if len(rest) < 4 {
		return hdr, nil, nil, ErrCorrupt
	}
	headerLen := int(binary.BigEndian.Uint32(rest[:4]))
	rest = rest[4:]
	if headerLen <= 0 || headerLen > maxHeader || headerLen > len(rest) {
		return hdr, nil, nil, ErrCorrupt
	}
	rawHeader := rest[:headerLen]
	if err := jsonx.Unmarshal(rawHeader, &hdr); err != nil {
		return hdr, nil, nil, ErrCorrupt
	}
	if hdr.Version != 1 || hdr.KeyID == "" || hdr.Scope == "" || hdr.Fingerprint == "" || hdr.Nonce == "" {
		return hdr, nil, nil, ErrCorrupt
	}
	ciphertext := rest[headerLen:]
	if len(ciphertext) < 16 {
		return hdr, nil, nil, ErrCorrupt
	}
	prefixLen := len(magic) + 4 + headerLen
	prefix := blob[:prefixLen]
	return hdr, prefix, ciphertext, nil
}

func deriveKey(master []byte, keyID, scope string) []byte {
	// HMAC-SHA256 KDF：与 scope/keyID 绑定，跨账号即使拿到同一主密钥也派生不同密钥。
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte("remilia-secret-envelope-v1\x00key\x00"))
	mac.Write([]byte(keyID))
	mac.Write([]byte{0})
	mac.Write([]byte(scope))
	prk := mac.Sum(nil)
	mac = hmac.New(sha256.New, prk)
	mac.Write([]byte("aes-256-gcm\x00"))
	return mac.Sum(nil)
}

func fingerprint(derived []byte, keyID, scope string) string {
	mac := hmac.New(sha256.New, derived)
	mac.Write([]byte("remilia-secret-envelope-fp-v1\x00"))
	mac.Write([]byte(keyID))
	mac.Write([]byte{0})
	mac.Write([]byte(scope))
	sum := mac.Sum(nil)
	return base64.RawStdEncoding.EncodeToString(sum[:8])
}
