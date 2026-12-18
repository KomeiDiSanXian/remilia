package main

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func writeTestKey(t *testing.T, dir, name, id string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := runKeygen([]string{"-out", path, "-id", id}); err != nil {
		t.Fatalf("runKeygen %s: %v", name, err)
	}
	return path
}

// setupSignedExternal 生成一套已签名外部插件夹具：密钥、manifest、artifact 和 lockfile。
func setupSignedExternal(t *testing.T, dir, prefix, keyID string) (keyPath, manifestPath, artifactPath, lockPath string) {
	t.Helper()
	keyPath = writeTestKey(t, dir, prefix+"-key.json", keyID)
	manifestPath = filepath.Join(dir, prefix+"-manifest.json")
	writeJSON(t, manifestPath, testManifest())
	artifactPath = filepath.Join(dir, prefix+".wasm")
	mustWriteFile(t, artifactPath, []byte("wasm-"+prefix))
	lockPath = filepath.Join(dir, prefix+".lock")
	if err := signPlugin(signOptions{
		KeyPath:      keyPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		LockfilePath: lockPath,
	}); err != nil {
		t.Fatalf("signPlugin %s: %v", prefix, err)
	}
	return keyPath, manifestPath, artifactPath, lockPath
}

// TestRunCLIDispatchUsageAndExitSemantics 覆盖 CLI 分发、用法输出、退出码语义，
// 以及 keygen/sign/verify 通过 runCLI 的完整成功与失败链路。
func TestRunCLIDispatchUsageAndExitSemantics(t *testing.T) {
	t.Run("no args", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI(nil, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit = %d, want 2", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
		if got := stderr.String(); !strings.Contains(got, "Usage:") || !strings.Contains(got, "keygen") {
			t.Fatalf("stderr missing usage:\n%s", got)
		}
	})

	for _, helpArg := range []string{"help", "-h", "--help"} {
		t.Run("help "+helpArg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runCLI([]string{helpArg}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit = %d, want 0", code)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
			got := stdout.String()
			for _, want := range []string{"plugin-sign - plugin supply chain signing tool", "keygen", "sign", "verify"} {
				if !strings.Contains(got, want) {
					t.Fatalf("help output missing %q:\n%s", want, got)
				}
			}
		})
	}

	t.Run("unknown command", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"bogus"}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit = %d, want 2", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
		got := stderr.String()
		if !strings.Contains(got, `unknown command "bogus"`) || !strings.Contains(got, "Usage:") {
			t.Fatalf("stderr = %q, want unknown command and usage", got)
		}
	})

	t.Run("usage errors exit 1", func(t *testing.T) {
		missingLock := filepath.Join(t.TempDir(), "missing.lock")
		cases := []struct {
			name string
			args []string
			want string
		}{
			{name: "keygen", args: []string{"keygen"}, want: "keygen: -out is required"},
			{name: "sign", args: []string{"sign"}, want: "sign: -key, -manifest and -lockfile are required"},
			{name: "verify", args: []string{"verify"}, want: "verify: -lockfile is required"},
			{
				name: "verify missing lockfile",
				args: []string{"verify", "-lockfile", missingLock, "-name", "weather"},
				want: "read lockfile",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				code := runCLI(tc.args, &stdout, &stderr)
				if code != 1 {
					t.Fatalf("exit = %d, want 1", code)
				}
				if stdout.Len() != 0 {
					t.Fatalf("stdout = %q, want empty", stdout.String())
				}
				got := stderr.String()
				if !strings.HasPrefix(got, "plugin-sign: ") || !strings.Contains(got, tc.want) {
					t.Fatalf("stderr = %q, want prefix and %q", got, tc.want)
				}
			})
		}
	})

	t.Run("invalid subcommand flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"keygen", "-nope"}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
		if got := stderr.String(); !strings.Contains(got, "flag provided but not defined") {
			t.Fatalf("stderr = %q, want flag parse error", got)
		}
	})

	t.Run("successful dispatch pipeline", func(t *testing.T) {
		dir := t.TempDir()
		keyPath := filepath.Join(dir, "key.json")
		manifestPath := filepath.Join(dir, "manifest.json")
		artifactPath := filepath.Join(dir, "plugin.wasm")
		lockPath := filepath.Join(dir, "plugin.lock")
		writeJSON(t, manifestPath, testManifest())
		mustWriteFile(t, artifactPath, []byte("wasm"))

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"keygen", "-out", keyPath, "-id", "cli"}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("keygen exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "wrote ") || !strings.Contains(stdout.String(), "key_id=cli") {
			t.Fatalf("keygen stdout = %q", stdout.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = runCLI([]string{
			"sign",
			"-key", keyPath,
			"-manifest", manifestPath,
			"-artifact", artifactPath,
			"-lockfile", lockPath,
		}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("sign exit=%d stderr=%s", code, stderr.String())
		}
		if got := stdout.String(); !strings.Contains(got, "signed weather@1.0.0 source=wasm key=cli") {
			t.Fatalf("sign stdout = %q", got)
		}

		stdout.Reset()
		stderr.Reset()
		code = runCLI([]string{
			"verify",
			"-lockfile", lockPath,
			"-manifest", manifestPath,
			"-artifact", artifactPath,
			"-key", keyPath,
		}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("verify exit=%d stderr=%s", code, stderr.String())
		}
		if got := stdout.String(); !strings.Contains(got, "verified weather@1.0.0 source=wasm key=cli") {
			t.Fatalf("verify stdout = %q", got)
		}

		stdout.Reset()
		stderr.Reset()
		code = runCLI([]string{
			"verify",
			"-lockfile", lockPath,
			"-manifest", manifestPath,
			"-artifact", artifactPath,
			"-key", keyPath,
			"-revoked", "cli",
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("verify revoked exit=%d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("verify revoked stdout = %q, want empty", stdout.String())
		}
		if got := stderr.String(); !strings.Contains(got, "signing key is revoked") {
			t.Fatalf("verify revoked stderr = %q", got)
		}
	})
}

// TestVerifyAcceptsRawPublicKeyFile 验证 verify 支持裸 base64 公钥文件（可带换行/空白），
// 并拒绝非法 base64 与错误长度的裸公钥。
func TestVerifyAcceptsRawPublicKeyFile(t *testing.T) {
	dir := t.TempDir()
	keyPath, manifestPath, artifactPath, lockPath := setupSignedExternal(t, dir, "raw", "deploy")
	key, err := loadKeyFile(keyPath)
	if err != nil {
		t.Fatalf("loadKeyFile: %v", err)
	}
	rawPath := filepath.Join(dir, "deploy.pub")
	mustWriteFile(t, rawPath, []byte(" \n"+key.PublicKey+"\n"))
	if err := verifyPlugin(verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{rawPath},
	}); err != nil {
		t.Fatalf("verify with raw public key: %v", err)
	}

	badRaw := filepath.Join(dir, "bad.pub")
	mustWriteFile(t, badRaw, []byte("not-base64!!!"))
	err = verifyPlugin(verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{badRaw},
	})
	if err == nil || !strings.Contains(err.Error(), "raw base64 public key") {
		t.Fatalf("malformed raw public key error = %v", err)
	}

	wrongLength := filepath.Join(dir, "short.pub")
	mustWriteFile(t, wrongLength, []byte(base64.StdEncoding.EncodeToString([]byte("short"))))
	err = verifyPlugin(verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{wrongLength},
	})
	if err == nil || !strings.Contains(err.Error(), "public_key decoded to") {
		t.Fatalf("wrong-length raw public key error = %v", err)
	}
}

// TestVerifyAcceptsMatchingKeyAmongMultiple 验证多把可信密钥中按条目 key_id
// 选择正确公钥，并覆盖 CLI 重复 -key 参数与裸公钥+JSON 混合输入。
func TestVerifyAcceptsMatchingKeyAmongMultiple(t *testing.T) {
	dir := t.TempDir()
	keyPath, manifestPath, artifactPath, lockPath := setupSignedExternal(t, dir, "multi", "deploy")
	otherKeyPath := writeTestKey(t, dir, "other-key.json", "other")
	for _, keys := range []stringList{
		{otherKeyPath, keyPath},
		{keyPath, otherKeyPath},
	} {
		if err := verifyPlugin(verifyOptions{
			LockfilePath: lockPath,
			ManifestPath: manifestPath,
			ArtifactPath: artifactPath,
			KeyPaths:     keys,
		}); err != nil {
			t.Fatalf("verify with keys %v: %v", keys, err)
		}
	}

	signerKey, err := loadKeyFile(keyPath)
	if err != nil {
		t.Fatalf("loadKeyFile signer: %v", err)
	}
	rawSigner := filepath.Join(dir, "signer.pub")
	mustWriteFile(t, rawSigner, []byte(signerKey.PublicKey))
	if err := verifyPlugin(verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{otherKeyPath, rawSigner},
	}); err != nil {
		t.Fatalf("verify with mixed raw/JSON keys: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{
		"verify",
		"-lockfile", lockPath,
		"-manifest", manifestPath,
		"-artifact", artifactPath,
		"-key", otherKeyPath,
		"-key", keyPath,
	}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("CLI verify multiple keys exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "verified weather@1.0.0") {
		t.Fatalf("CLI verify multiple keys stdout = %q", stdout.String())
	}
}

// TestVerifyRejectsDuplicateTrustedKeyIDs 验证重复 key_id 的可信密钥文件被拒绝，
// 而不是静默覆盖 map 中先前的公钥。
func TestVerifyRejectsDuplicateTrustedKeyIDs(t *testing.T) {
	dir := t.TempDir()
	keyPath, manifestPath, artifactPath, lockPath := setupSignedExternal(t, dir, "dup", "dup")
	otherKeyPath := writeTestKey(t, dir, "other-key.json", "dup")
	err := verifyPlugin(verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{keyPath, otherKeyPath},
	})
	if err == nil || !strings.Contains(err.Error(), `duplicate key id "dup"`) {
		t.Fatalf("duplicate key id error = %v", err)
	}
}

// TestVerifyByNameWithoutManifest 验证只给 -name 时按 lockfile 条目验签，并覆盖
// 缺名、未知插件名、-name 与 manifest 冲突以及 artifact 篡改等错误。
func TestVerifyByNameWithoutManifest(t *testing.T) {
	dir := t.TempDir()
	keyPath, manifestPath, artifactPath, lockPath := setupSignedExternal(t, dir, "byname", "deploy")
	base := verifyOptions{
		LockfilePath: lockPath,
		Name:         "weather",
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{keyPath},
	}
	if err := verifyPlugin(base); err != nil {
		t.Fatalf("verify by name: %v", err)
	}

	missing := base
	missing.Name = "missing"
	if err := verifyPlugin(missing); err == nil || !strings.Contains(err.Error(), `is not in`) {
		t.Fatalf("unknown plugin name error = %v", err)
	}

	noName := verifyOptions{
		LockfilePath: lockPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{keyPath},
	}
	if err := verifyPlugin(noName); err == nil || !strings.Contains(err.Error(), "-name or -manifest is required") {
		t.Fatalf("missing name error = %v", err)
	}

	mismatch := base
	mismatch.ManifestPath = manifestPath
	mismatch.Name = "other"
	if err := verifyPlugin(mismatch); err == nil || !strings.Contains(err.Error(), "does not match manifest name") {
		t.Fatalf("name mismatch error = %v", err)
	}

	tamperedPath := filepath.Join(dir, "tampered.wasm")
	mustWriteFile(t, tamperedPath, []byte("wasm-tampered"))
	tampered := base
	tampered.ArtifactPath = tamperedPath
	if err := verifyPlugin(tampered); err == nil || !strings.Contains(err.Error(), "artifact hash mismatch") {
		t.Fatalf("tampered artifact error = %v", err)
	}
}

// TestVerifyRejectsBitFlippedSignature 验证签名本身被逐字节校验：仅翻转签名
// 的首字节（manifest/artifact 哈希均不变）必须被拒绝，防止只比较哈希不验签。
func TestVerifyRejectsBitFlippedSignature(t *testing.T) {
	dir := t.TempDir()
	keyPath, manifestPath, artifactPath, lockPath := setupSignedExternal(t, dir, "bitflip", "deploy")
	lock, err := trust.LoadLockfile(lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile: %v", err)
	}
	entry, ok := lock.Entry("weather")
	if !ok {
		t.Fatal("weather entry missing")
	}
	raw, err := base64.StdEncoding.DecodeString(entry.Signature)
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	raw[0] ^= 0x01
	entry.Signature = base64.StdEncoding.EncodeToString(raw)
	if err := lock.Set(entry); err != nil {
		t.Fatalf("Set flipped entry: %v", err)
	}
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatalf("SaveLockfile: %v", err)
	}
	err = verifyPlugin(verifyOptions{
		LockfilePath: lockPath,
		ManifestPath: manifestPath,
		ArtifactPath: artifactPath,
		KeyPaths:     stringList{keyPath},
	})
	if err == nil || !strings.Contains(err.Error(), "signature verification failed") {
		t.Fatalf("bit-flipped signature error = %v", err)
	}
}

// TestSignPreservesExistingLockfileEntries 验证给新插件签名时必须保留已有
// lockfile 条目（含 builtin 与已签名插件），同名重签只替换目标条目不产生重复。
func TestSignPreservesExistingLockfileEntries(t *testing.T) {
	dir := t.TempDir()
	keyA := writeTestKey(t, dir, "key-a.json", "key-a")
	keyB := writeTestKey(t, dir, "key-b.json", "key-b")

	manifestA := testManifest()
	manifestA.Name = "alpha"
	manifestAPath := filepath.Join(dir, "alpha.json")
	writeJSON(t, manifestAPath, manifestA)
	artifactA := filepath.Join(dir, "alpha.wasm")
	mustWriteFile(t, artifactA, []byte("wasm-alpha"))

	manifestB := testManifest()
	manifestB.Name = "beta"
	manifestBPath := filepath.Join(dir, "beta.json")
	writeJSON(t, manifestBPath, manifestB)
	artifactB := filepath.Join(dir, "beta.wasm")
	mustWriteFile(t, artifactB, []byte("wasm-beta"))

	lockPath := filepath.Join(dir, "plugin.lock")
	lock := trust.NewLockfile()
	pingEntry := trust.Entry{
		Name:           "ping",
		Version:        "1.0.0",
		Source:         "builtin",
		ManifestSHA256: trust.HashBytes([]byte("ping")),
	}
	if err := lock.Set(pingEntry); err != nil {
		t.Fatalf("Set ping: %v", err)
	}
	if err := trust.SaveLockfile(lockPath, lock); err != nil {
		t.Fatalf("SaveLockfile initial: %v", err)
	}
	if err := signPlugin(signOptions{KeyPath: keyA, ManifestPath: manifestAPath, ArtifactPath: artifactA, LockfilePath: lockPath}); err != nil {
		t.Fatalf("sign alpha: %v", err)
	}
	afterAlpha, err := trust.LoadLockfile(lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile after alpha: %v", err)
	}
	alphaBefore, ok := afterAlpha.Entry("alpha")
	if !ok {
		t.Fatal("alpha missing after signing alpha")
	}
	if _, ok := afterAlpha.Entry("ping"); !ok {
		t.Fatal("ping missing after signing alpha")
	}

	if err := signPlugin(signOptions{KeyPath: keyB, ManifestPath: manifestBPath, ArtifactPath: artifactB, LockfilePath: lockPath}); err != nil {
		t.Fatalf("sign beta: %v", err)
	}
	afterBeta, err := trust.LoadLockfile(lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile after beta: %v", err)
	}
	names := afterBeta.Names()
	if len(names) != 3 || names[0] != "alpha" || names[1] != "beta" || names[2] != "ping" {
		t.Fatalf("lockfile names = %v, want [alpha beta ping]", names)
	}
	alphaAfter, ok := afterBeta.Entry("alpha")
	if !ok || alphaAfter != alphaBefore {
		t.Fatalf("alpha entry changed: before=%+v after=%+v ok=%v", alphaBefore, alphaAfter, ok)
	}
	pingAfter, ok := afterBeta.Entry("ping")
	if !ok || pingAfter != pingEntry {
		t.Fatalf("ping entry changed: before=%+v after=%+v ok=%v", pingEntry, pingAfter, ok)
	}
	betaAfter, ok := afterBeta.Entry("beta")
	if !ok || !betaAfter.Signed() || betaAfter.KeyID != "key-b" || betaAfter.Version != "1.0.0" {
		t.Fatalf("beta entry = %+v ok=%v", betaAfter, ok)
	}

	manifestB2 := manifestB
	manifestB2.Version = "2.0.0"
	manifestB2Path := filepath.Join(dir, "beta2.json")
	writeJSON(t, manifestB2Path, manifestB2)
	if err := signPlugin(signOptions{KeyPath: keyA, ManifestPath: manifestB2Path, ArtifactPath: artifactB, LockfilePath: lockPath}); err != nil {
		t.Fatalf("re-sign beta: %v", err)
	}
	afterResign, err := trust.LoadLockfile(lockPath)
	if err != nil {
		t.Fatalf("LoadLockfile after resign: %v", err)
	}
	if got := afterResign.Names(); len(got) != 3 {
		t.Fatalf("re-sign changed entry count: %v", got)
	}
	betaResigned, ok := afterResign.Entry("beta")
	if !ok || betaResigned.Version != "2.0.0" || betaResigned.KeyID != "key-a" {
		t.Fatalf("re-signed beta = %+v ok=%v", betaResigned, ok)
	}

	badLock := filepath.Join(dir, "malformed.lock")
	original := []byte("{not-a-lockfile")
	mustWriteFile(t, badLock, original)
	err = signPlugin(signOptions{KeyPath: keyA, ManifestPath: manifestAPath, ArtifactPath: artifactA, LockfilePath: badLock})
	if err == nil || !strings.Contains(err.Error(), "decode lockfile") {
		t.Fatalf("malformed existing lockfile error = %v", err)
	}
	unchanged, readErr := os.ReadFile(badLock)
	if readErr != nil {
		t.Fatalf("ReadFile malformed lockfile: %v", readErr)
	}
	if !bytes.Equal(unchanged, original) {
		t.Fatalf("malformed lockfile was overwritten: got %q, want %q", unchanged, original)
	}
}

// TestExternalPluginRequiresArtifact 验证 wasm 等外部插件在签名与验证时都必须
// 提供 artifact，且签名被拒绝时不会创建新的 lockfile。
func TestExternalPluginRequiresArtifact(t *testing.T) {
	dir := t.TempDir()
	keyPath := writeTestKey(t, dir, "key.json", "deploy")
	manifestPath := filepath.Join(dir, "manifest.json")
	writeJSON(t, manifestPath, testManifest())
	lockPath := filepath.Join(dir, "plugin.lock")

	err := signPlugin(signOptions{KeyPath: keyPath, ManifestPath: manifestPath, LockfilePath: lockPath})
	if err == nil || !strings.Contains(err.Error(), `wasm plugin "weather" requires -artifact`) {
		t.Fatalf("sign without artifact error = %v", err)
	}
	if _, statErr := os.Stat(lockPath); !os.IsNotExist(statErr) {
		t.Fatalf("rejected sign must not create lockfile: %v", statErr)
	}

	artifactPath := filepath.Join(dir, "plugin.wasm")
	mustWriteFile(t, artifactPath, []byte("wasm"))
	if err := signPlugin(signOptions{KeyPath: keyPath, ManifestPath: manifestPath, ArtifactPath: artifactPath, LockfilePath: lockPath}); err != nil {
		t.Fatalf("sign with artifact: %v", err)
	}
	for name, opts := range map[string]verifyOptions{
		"with manifest": {
			LockfilePath: lockPath,
			ManifestPath: manifestPath,
			KeyPaths:     stringList{keyPath},
		},
		"by name": {
			LockfilePath: lockPath,
			Name:         "weather",
			KeyPaths:     stringList{keyPath},
		},
	} {
		err := verifyPlugin(opts)
		if err == nil || !strings.Contains(err.Error(), `wasm plugin "weather" requires -artifact`) {
			t.Fatalf("verify without artifact (%s) error = %v", name, err)
		}
	}
}

// TestSignRejectsMalformedKeyInputs 覆盖密钥文件的缺失、JSON 损坏、非法 schema/
// 算法、非法 base64/长度、公私钥不匹配、缺少私钥或 key_id 等输入，并验证失败
// 时不产生 lockfile。
func TestSignRejectsMalformedKeyInputs(t *testing.T) {
	dir := t.TempDir()
	validKeyPath := writeTestKey(t, dir, "valid.json", "deploy")
	otherKeyPath := writeTestKey(t, dir, "other.json", "other")
	baseKey, err := loadKeyFile(validKeyPath)
	if err != nil {
		t.Fatalf("loadKeyFile valid: %v", err)
	}
	otherKey, err := loadKeyFile(otherKeyPath)
	if err != nil {
		t.Fatalf("loadKeyFile other: %v", err)
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	writeJSON(t, manifestPath, testManifest())
	artifactPath := filepath.Join(dir, "plugin.wasm")
	mustWriteFile(t, artifactPath, []byte("wasm"))

	cases := []struct {
		name  string
		write func(path string)
		want  string
	}{
		{
			name:  "missing file",
			write: func(string) {},
			want:  "read key",
		},
		{
			name: "malformed json",
			write: func(path string) {
				mustWriteFile(t, path, []byte("{not-json"))
			},
			want: "decode key",
		},
		{
			name: "unsupported schema",
			write: func(path string) {
				k := baseKey
				k.Schema = 2
				writeJSON(t, path, k)
			},
			want: "unsupported schema 2",
		},
		{
			name: "unsupported algorithm",
			write: func(path string) {
				k := baseKey
				k.Algorithm = "rsa"
				writeJSON(t, path, k)
			},
			want: `unsupported algorithm "rsa"`,
		},
		{
			name: "invalid public key base64",
			write: func(path string) {
				k := baseKey
				k.PublicKey = "!!!"
				writeJSON(t, path, k)
			},
			want: "public_key is not valid base64",
		},
		{
			name: "wrong public key length",
			write: func(path string) {
				k := baseKey
				k.PublicKey = base64.StdEncoding.EncodeToString([]byte("short"))
				writeJSON(t, path, k)
			},
			want: "public_key decoded to",
		},
		{
			name: "invalid private key base64",
			write: func(path string) {
				k := baseKey
				k.PrivateKey = "!!!"
				writeJSON(t, path, k)
			},
			want: "private_key is not valid base64",
		},
		{
			name: "wrong private key length",
			write: func(path string) {
				k := baseKey
				k.PrivateKey = base64.StdEncoding.EncodeToString([]byte("short"))
				writeJSON(t, path, k)
			},
			want: "private_key decoded to",
		},
		{
			name: "mismatched keypair",
			write: func(path string) {
				k := baseKey
				k.PrivateKey = otherKey.PrivateKey
				writeJSON(t, path, k)
			},
			want: "private and public keys do not match",
		},
		{
			name: "missing private key",
			write: func(path string) {
				k := baseKey
				k.PrivateKey = ""
				writeJSON(t, path, k)
			},
			want: "has no private_key",
		},
		{
			name: "missing key id",
			write: func(path string) {
				k := baseKey
				k.KeyID = ""
				writeJSON(t, path, k)
			},
			want: "key id is required",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sub := t.TempDir()
			keyPath := filepath.Join(sub, "key.json")
			tc.write(keyPath)
			lockPath := filepath.Join(sub, "plugin.lock")
			err := signPlugin(signOptions{
				KeyPath:      keyPath,
				ManifestPath: manifestPath,
				ArtifactPath: artifactPath,
				LockfilePath: lockPath,
			})
			if err == nil {
				t.Fatal("signPlugin should fail")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
			if _, statErr := os.Stat(lockPath); !os.IsNotExist(statErr) {
				t.Fatalf("failed sign created lockfile: %v", statErr)
			}
		})
	}
}

// TestSignRejectsMalformedAndInvalidManifests 覆盖 manifest 缺失、JSON 损坏与
// Validate 拒绝的组合，并验证失败时不产生 lockfile。
func TestSignRejectsMalformedAndInvalidManifests(t *testing.T) {
	dir := t.TempDir()
	keyPath := writeTestKey(t, dir, "key.json", "deploy")
	artifactPath := filepath.Join(dir, "plugin.wasm")
	mustWriteFile(t, artifactPath, []byte("wasm"))

	cases := []struct {
		name  string
		write func(path string)
		want  string
	}{
		{
			name:  "missing file",
			write: func(string) {},
			want:  "read manifest",
		},
		{
			name: "malformed json",
			write: func(path string) {
				mustWriteFile(t, path, []byte(`{"api_version":`))
			},
			want: "decode manifest",
		},
		{
			name: "missing name",
			write: func(path string) {
				m := testManifest()
				m.Name = ""
				writeJSON(t, path, m)
			},
			want: "manifest name is required",
		},
		{
			name: "invalid scope",
			write: func(path string) {
				m := testManifest()
				m.Scope = "bogus"
				writeJSON(t, path, m)
			},
			want: "invalid scope",
		},
		{
			name: "builtin with sandbox isolation",
			write: func(path string) {
				m := testManifest()
				m.Source = "builtin"
				m.Isolation = "sandbox"
				writeJSON(t, path, m)
			},
			want: "must use inproc isolation",
		},
		{
			name: "process runtime not implemented",
			write: func(path string) {
				m := testManifest()
				m.Source = "process"
				m.Isolation = "process"
				writeJSON(t, path, m)
			},
			want: "process runtime not implemented",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sub := t.TempDir()
			manifestPath := filepath.Join(sub, "manifest.json")
			tc.write(manifestPath)
			lockPath := filepath.Join(sub, "plugin.lock")
			err := signPlugin(signOptions{
				KeyPath:      keyPath,
				ManifestPath: manifestPath,
				ArtifactPath: artifactPath,
				LockfilePath: lockPath,
			})
			if err == nil {
				t.Fatal("signPlugin should fail")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
			if _, statErr := os.Stat(lockPath); !os.IsNotExist(statErr) {
				t.Fatalf("failed sign created lockfile: %v", statErr)
			}
		})
	}
}

// TestVerifyRejectsMalformedTrustedKeysAndManifests 覆盖 verify 侧对非法可信
// 密钥文件（schema/算法/不匹配/损坏/裸公钥长度）与非法 manifest 的拒绝。
func TestVerifyRejectsMalformedTrustedKeysAndManifests(t *testing.T) {
	dir := t.TempDir()
	keyPath, manifestPath, artifactPath, lockPath := setupSignedExternal(t, dir, "verifybad", "deploy")
	baseKey, err := loadKeyFile(keyPath)
	if err != nil {
		t.Fatalf("loadKeyFile: %v", err)
	}
	otherKeyPath := writeTestKey(t, dir, "other-key.json", "other")
	otherKey, err := loadKeyFile(otherKeyPath)
	if err != nil {
		t.Fatalf("loadKeyFile other: %v", err)
	}

	keyCases := []struct {
		name  string
		write func(path string)
		want  string
	}{
		{
			name: "unsupported schema",
			write: func(path string) {
				k := baseKey
				k.Schema = 2
				writeJSON(t, path, k)
			},
			want: "unsupported schema 2",
		},
		{
			name: "unsupported algorithm",
			write: func(path string) {
				k := baseKey
				k.Algorithm = "rsa"
				writeJSON(t, path, k)
			},
			want: `unsupported algorithm "rsa"`,
		},
		{
			name: "mismatched keypair",
			write: func(path string) {
				k := baseKey
				k.PrivateKey = otherKey.PrivateKey
				writeJSON(t, path, k)
			},
			want: "do not match",
		},
		{
			name: "malformed json",
			write: func(path string) {
				mustWriteFile(t, path, []byte("{bad"))
			},
			want: "decode key",
		},
		{
			name: "raw wrong length",
			write: func(path string) {
				mustWriteFile(t, path, []byte(base64.StdEncoding.EncodeToString([]byte("short"))))
			},
			want: "public_key decoded to",
		},
	}
	for _, tc := range keyCases {
		t.Run("key/"+tc.name, func(t *testing.T) {
			sub := t.TempDir()
			badKeyPath := filepath.Join(sub, "bad-key")
			tc.write(badKeyPath)
			err := verifyPlugin(verifyOptions{
				LockfilePath: lockPath,
				ManifestPath: manifestPath,
				ArtifactPath: artifactPath,
				KeyPaths:     stringList{badKeyPath},
			})
			if err == nil {
				t.Fatal("verifyPlugin should reject malformed key")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}

	manifestCases := []struct {
		name  string
		write func(path string)
		want  string
	}{
		{
			name: "malformed json",
			write: func(path string) {
				mustWriteFile(t, path, []byte(`{"name":`))
			},
			want: "decode manifest",
		},
		{
			name: "invalid manifest",
			write: func(path string) {
				m := testManifest()
				m.Name = ""
				writeJSON(t, path, m)
			},
			want: "manifest name is required",
		},
	}
	for _, tc := range manifestCases {
		t.Run("manifest/"+tc.name, func(t *testing.T) {
			sub := t.TempDir()
			badManifest := filepath.Join(sub, "bad-manifest.json")
			tc.write(badManifest)
			err := verifyPlugin(verifyOptions{
				LockfilePath: lockPath,
				ManifestPath: badManifest,
				ArtifactPath: artifactPath,
				KeyPaths:     stringList{keyPath},
			})
			if err == nil {
				t.Fatal("verifyPlugin should reject malformed manifest")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
