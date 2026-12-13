// Command plugin-sign 生成插件签名密钥、为外部插件签名并校验 lockfile（#239）。
//
// 用法：
//
//	go run ./cmd/plugin-sign keygen -out key.json [-id deploy-2026]
//	go run ./cmd/plugin-sign sign -key key.json -manifest manifest.json \
//	    -artifact plugin.wasm -lockfile plugin.lock
//	go run ./cmd/plugin-sign verify -lockfile plugin.lock -key key.pub \
//	    -artifact plugin.wasm [-manifest manifest.json]
//
// builtin/native 由构建过程信任，通常只写 lockfile 条目不签名；wasm
// 必须同时签名 manifest 与 artifact（process 运行时未实现）。
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

const keyFileSchema = 1

type keyFile struct {
	Schema     int    `json:"schema"`
	KeyID      string `json:"key_id"`
	Algorithm  string `json:"algorithm"`
	PrivateKey string `json:"private_key,omitempty"`
	PublicKey  string `json:"public_key"`
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(value string) error {
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			*s = append(*s, item)
		}
	}
	return nil
}

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "keygen":
		err = runKeygen(os.Args[2:])
	case "sign":
		err = runSign(os.Args[2:])
	case "verify":
		err = runVerify(os.Args[2:])
	case "-h", "--help", "help":
		usage(os.Stdout)
		return
	default:
		fmt.Fprintf(os.Stderr, "plugin-sign: unknown command %q\n", os.Args[1])
		usage(os.Stderr)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "plugin-sign: %v\n", err)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, `plugin-sign - plugin supply chain signing tool

Usage:
  plugin-sign keygen -out key.json [-id <key-id>]
  plugin-sign sign -key key.json -manifest manifest.json -artifact <path> -lockfile plugin.lock
  plugin-sign verify -lockfile plugin.lock -key <key.json|key.pub> -artifact <path> [-manifest manifest.json] [-name <plugin>] [-revoked id1,id2]

Notes:
  - keygen writes both the private and public key (JSON, 0600).
  - sign canonicalizes the manifest through plugin.Manifest; formatting changes do not invalidate signatures.
  - wasm entries always require an artifact; builtin/native entries may omit it.
  - verify accepts a keygen JSON file or a raw base64 ed25519 public key.`)
}

func runKeygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	out := fs.String("out", "", "output key file (JSON)")
	id := fs.String("id", "", "key id (default: derived from the public key)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("keygen: -out is required")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("keygen: %w", err)
	}
	keyID := strings.TrimSpace(*id)
	if keyID == "" {
		keyID = deriveKeyID(pub)
	}
	key := keyFile{
		Schema:     keyFileSchema,
		KeyID:      keyID,
		Algorithm:  "ed25519",
		PrivateKey: base64.StdEncoding.EncodeToString(priv),
		PublicKey:  base64.StdEncoding.EncodeToString(pub),
	}
	data, err := jsonx.MarshalIndent(key)
	if err != nil {
		return fmt.Errorf("keygen: encode key: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(*out, data, 0o600); err != nil {
		return fmt.Errorf("keygen: write %s: %w", *out, err)
	}
	fmt.Printf("wrote %s (key_id=%s)\n", *out, keyID)
	return nil
}

func deriveKeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return "ed25519-" + hex.EncodeToString(sum[:8])
}

type signOptions struct {
	KeyPath      string
	ManifestPath string
	ArtifactPath string
	LockfilePath string
}

func runSign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	opts := signOptions{}
	fs.StringVar(&opts.KeyPath, "key", "", "private key JSON from keygen")
	fs.StringVar(&opts.ManifestPath, "manifest", "", "plugin manifest JSON")
	fs.StringVar(&opts.ArtifactPath, "artifact", "", "plugin artifact (wasm/process); optional for builtin/native")
	fs.StringVar(&opts.LockfilePath, "lockfile", "", "plugin lockfile to update")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return signPlugin(opts)
}

func signPlugin(opts signOptions) error {
	if opts.KeyPath == "" || opts.ManifestPath == "" || opts.LockfilePath == "" {
		return errors.New("sign: -key, -manifest and -lockfile are required")
	}
	key, err := loadKeyFile(opts.KeyPath)
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	if key.PrivateKey == "" {
		return fmt.Errorf("sign: %s has no private_key", opts.KeyPath)
	}
	privateKey, err := decodePrivateKey(key.PrivateKey)
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	manifest, err := loadManifest(opts.ManifestPath)
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	var artifact []byte
	if opts.ArtifactPath != "" {
		artifact, err = os.ReadFile(opts.ArtifactPath)
		if err != nil {
			return fmt.Errorf("sign: read artifact %s: %w", opts.ArtifactPath, err)
		}
	} else if trust.IsExternalSource(string(manifest.Source)) {
		return fmt.Errorf("sign: %s plugin %q requires -artifact", manifest.Source, manifest.Name)
	}
	signer, err := trust.NewSigner(key.KeyID, privateKey)
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	entry, err := signer.SignDescriptor(trust.Descriptor{
		Name:    manifest.Name,
		Version: manifest.Version,
		Source:  string(manifest.Source),
	}, manifest, artifact)
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	lock, err := loadOrCreateLockfile(opts.LockfilePath)
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	if err := lock.Set(entry); err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	if err := trust.SaveLockfile(opts.LockfilePath, lock); err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	fmt.Printf("signed %s@%s source=%s key=%s -> %s\n",
		entry.Name, entry.Version, entry.Source, entry.KeyID, opts.LockfilePath)
	return nil
}

type verifyOptions struct {
	LockfilePath string
	ManifestPath string
	ArtifactPath string
	Name         string
	KeyPaths     stringList
	Revoked      stringList
}

func runVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	opts := verifyOptions{}
	fs.StringVar(&opts.LockfilePath, "lockfile", "", "plugin lockfile")
	fs.StringVar(&opts.ManifestPath, "manifest", "", "optional plugin manifest JSON")
	fs.StringVar(&opts.ArtifactPath, "artifact", "", "plugin artifact bytes")
	fs.StringVar(&opts.Name, "name", "", "plugin name (required when -manifest is omitted)")
	fs.Var(&opts.KeyPaths, "key", "trusted public key file or keygen JSON (repeatable)")
	fs.Var(&opts.Revoked, "revoked", "revoked key ids (repeatable/comma-separated)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return verifyPlugin(opts)
}

func verifyPlugin(opts verifyOptions) error {
	if opts.LockfilePath == "" {
		return errors.New("verify: -lockfile is required")
	}
	lock, err := trust.LoadLockfile(opts.LockfilePath)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(opts.Name)
	var manifest *plugin.Manifest
	if opts.ManifestPath != "" {
		m, err := loadManifest(opts.ManifestPath)
		if err != nil {
			return fmt.Errorf("verify: %w", err)
		}
		manifest = &m
		if name != "" && name != m.Name {
			return fmt.Errorf("verify: -name %q does not match manifest name %q", name, m.Name)
		}
		name = m.Name
	}
	if name == "" {
		return errors.New("verify: -name or -manifest is required")
	}
	entry, ok := lock.Entry(name)
	if !ok {
		return fmt.Errorf("verify: plugin %q is not in %s", name, opts.LockfilePath)
	}
	if manifest != nil {
		if manifest.Version != entry.Version {
			return fmt.Errorf("verify: %q version drift: manifest=%s lockfile=%s", name, manifest.Version, entry.Version)
		}
		if string(manifest.Source) != entry.Source {
			return fmt.Errorf("verify: %q source drift: manifest=%s lockfile=%s", name, manifest.Source, entry.Source)
		}
		manifestHash, err := trust.HashManifest(*manifest)
		if err != nil {
			return fmt.Errorf("verify: %w", err)
		}
		if manifestHash != entry.ManifestSHA256 {
			return fmt.Errorf("verify: %q manifest hash mismatch: lockfile=%s actual=%s", name, entry.ManifestSHA256, manifestHash)
		}
	}
	if opts.ArtifactPath != "" {
		artifact, err := os.ReadFile(opts.ArtifactPath)
		if err != nil {
			return fmt.Errorf("verify: read artifact %s: %w", opts.ArtifactPath, err)
		}
		actual := trust.HashBytes(artifact)
		if entry.ArtifactSHA256 == "" {
			return fmt.Errorf("verify: %q lockfile has no artifact_sha256", name)
		}
		if actual != entry.ArtifactSHA256 {
			return fmt.Errorf("verify: %q artifact hash mismatch: lockfile=%s actual=%s", name, entry.ArtifactSHA256, actual)
		}
	} else if trust.IsExternalSource(entry.Source) {
		return fmt.Errorf("verify: %s plugin %q requires -artifact", entry.Source, name)
	}
	if len(opts.KeyPaths) == 0 {
		return errors.New("verify: at least one -key is required")
	}
	trusted, err := loadTrustedKeys(opts.KeyPaths, entry.KeyID)
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	revoked := make([]string, 0, len(opts.Revoked))
	for _, id := range opts.Revoked {
		revoked = append(revoked, strings.TrimSpace(id))
	}
	if err := trust.VerifyEntrySignature(entry, trusted, revoked); err != nil {
		return err
	}
	fmt.Printf("verified %s@%s source=%s key=%s\n", entry.Name, entry.Version, entry.Source, entry.KeyID)
	return nil
}

func loadOrCreateLockfile(path string) (*trust.Lockfile, error) {
	lock, err := trust.LoadLockfile(path)
	if err == nil {
		return lock, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return trust.NewLockfile(), nil
	}
	return nil, err
}

func loadManifest(path string) (plugin.Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return plugin.Manifest{}, fmt.Errorf("read manifest %s: %w", path, err)
	}
	var manifest plugin.Manifest
	if err := jsonx.Unmarshal(data, &manifest); err != nil {
		return plugin.Manifest{}, fmt.Errorf("decode manifest %s: %w", path, err)
	}
	if err := manifest.Validate(); err != nil {
		return plugin.Manifest{}, fmt.Errorf("manifest %s: %w", path, err)
	}
	return manifest, nil
}

func loadKeyFile(path string) (keyFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return keyFile{}, fmt.Errorf("read key %s: %w", path, err)
	}
	var key keyFile
	if err := jsonx.Unmarshal(data, &key); err != nil {
		return keyFile{}, fmt.Errorf("decode key %s: %w", path, err)
	}
	if key.Schema != 0 && key.Schema != keyFileSchema {
		return keyFile{}, fmt.Errorf("key %s: unsupported schema %d", path, key.Schema)
	}
	if key.Algorithm != "" && !strings.EqualFold(key.Algorithm, "ed25519") {
		return keyFile{}, fmt.Errorf("key %s: unsupported algorithm %q", path, key.Algorithm)
	}
	if _, err := decodePublicKey(key.PublicKey); err != nil {
		return keyFile{}, fmt.Errorf("key %s: %w", path, err)
	}
	if key.PrivateKey != "" {
		priv, err := decodePrivateKey(key.PrivateKey)
		if err != nil {
			return keyFile{}, fmt.Errorf("key %s: %w", path, err)
		}
		pub, err := decodePublicKey(key.PublicKey)
		if err != nil {
			return keyFile{}, fmt.Errorf("key %s: %w", path, err)
		}
		if !priv.Public().(ed25519.PublicKey).Equal(pub) {
			return keyFile{}, fmt.Errorf("key %s: private and public keys do not match", path)
		}
	}
	return key, nil
}

func decodePublicKey(encoded string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, fmt.Errorf("public_key is not valid base64: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public_key decoded to %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

func decodePrivateKey(encoded string) (ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, fmt.Errorf("private_key is not valid base64: %w", err)
	}
	if len(raw) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("private_key decoded to %d bytes, want %d", len(raw), ed25519.PrivateKeySize)
	}
	return ed25519.PrivateKey(raw), nil
}

func loadTrustedKeys(paths []string, fallbackKeyID string) (map[string]ed25519.PublicKey, error) {
	out := make(map[string]ed25519.PublicKey, len(paths))
	for _, path := range paths {
		key, err := loadKeyFile(path)
		if err != nil {
			// 允许直接使用 keygen 输出的 public_key 或裸 base64 文本。
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return nil, err
			}
			pub, decodeErr := decodePublicKey(string(data))
			if decodeErr != nil {
				return nil, fmt.Errorf("%w (also not a raw base64 public key: %v)", err, decodeErr)
			}
			key = keyFile{KeyID: fallbackKeyID, PublicKey: base64.StdEncoding.EncodeToString(pub)}
		}
		id := strings.TrimSpace(key.KeyID)
		if id == "" {
			id = fallbackKeyID
		}
		if id == "" {
			return nil, fmt.Errorf("key %s: key_id is required (or use a lockfile entry with key_id)", path)
		}
		if _, dup := out[id]; dup {
			return nil, fmt.Errorf("key %s: duplicate key id %q", path, id)
		}
		pub, err := decodePublicKey(key.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("key %s: %w", path, err)
		}
		out[id] = pub
	}
	return out, nil
}
