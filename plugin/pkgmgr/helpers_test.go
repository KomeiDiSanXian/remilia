package pkgmgr

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

type testKey struct {
	id      string
	public  ed25519.PublicKey
	private ed25519.PrivateKey
}

func newTestKey(id string, seed byte) testKey {
	var seedBytes [ed25519.SeedSize]byte
	for i := range seedBytes {
		seedBytes[i] = seed + byte(i*7+3)
	}
	priv := ed25519.NewKeyFromSeed(seedBytes[:])
	pub := priv.Public().(ed25519.PublicKey)
	return testKey{id: id, public: pub, private: priv}
}

func (k testKey) publicBase64() string {
	return base64.StdEncoding.EncodeToString(k.public)
}

func (k testKey) privateString() string {
	return base64.StdEncoding.EncodeToString(k.private)
}

func signEntryForTest(t *testing.T, key testKey, manifest plugin.Manifest, artifact []byte) (trust.Entry, error) {
	t.Helper()
	signer, err := trust.NewSigner(key.id, key.private)
	if err != nil {
		return trust.Entry{}, err
	}
	return signer.SignDescriptor(trust.Descriptor{
		Name: manifest.Name, Version: manifest.Version, Source: string(manifest.Source),
	}, manifest, artifact)
}

func mustJSONIndent(t *testing.T, value any) []byte {
	t.Helper()
	data, err := jsonx.MarshalIndent(value)
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	return append(data, '\n')
}

func editExternalPluginsInto(path, name string, entry *ExternalPlugin) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	updated, err := editExternalPlugins(raw, name, entry)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, updated, 0o600); err != nil {
		return nil, err
	}
	return updated, nil
}

func testManifest(name, version, scope string) plugin.Manifest {
	if scope == "" {
		scope = string(plugin.ScopeAccount)
	}
	return plugin.Manifest{
		APIVersion: "v2",
		Name:       name,
		Version:    version,
		Scope:      plugin.Scope(scope),
		Source:     plugin.SourceWASM,
		Isolation:  plugin.IsolationSandbox,
	}
}

func deterministicNow() time.Time {
	return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
}

func testConfigBody(e *testEnv) string {
	var b strings.Builder
	b.WriteString("version: 1\n")
	b.WriteString("plugins:\n")
	b.WriteString("  trust:\n")
	b.WriteString("    keys:\n")
	b.WriteString(fmt.Sprintf("      - id: %s\n", e.key.id))
	b.WriteString(fmt.Sprintf("        public_key: %q\n", e.key.publicBase64()))
	b.WriteString(fmt.Sprintf("    lockfile: %q\n", filepath.ToSlash(e.lockPath)))
	b.WriteString("    require_signature: true\n")
	b.WriteString("  registry:\n")
	b.WriteString("    sources:\n")
	for _, source := range e.cfg.Sources {
		b.WriteString(fmt.Sprintf("      - name: %s\n", source.Name))
		b.WriteString(fmt.Sprintf("        type: %s\n", source.Type))
		if source.Path != "" {
			b.WriteString(fmt.Sprintf("        path: %q\n", filepath.ToSlash(source.Path)))
		}
		if source.URL != "" {
			b.WriteString(fmt.Sprintf("        url: %q\n", source.URL))
		}
		if source.TokenEnv != "" {
			b.WriteString(fmt.Sprintf("        token_env: %q\n", source.TokenEnv))
		}
		if source.CAFile != "" {
			b.WriteString(fmt.Sprintf("        ca_file: %q\n", filepath.ToSlash(source.CAFile)))
		}
	}
	b.WriteString(fmt.Sprintf("    install_dir: %q\n", filepath.ToSlash(e.installDir)))
	b.WriteString(fmt.Sprintf("    state_dir: %q\n", filepath.ToSlash(e.stateDir)))
	b.WriteString(fmt.Sprintf("    channel: %s\n", e.cfg.Channel))
	b.WriteString(fmt.Sprintf("    timeout: %s\n", e.cfg.Timeout))
	b.WriteString(fmt.Sprintf("    retries: %d\n", e.cfg.Retries))
	return b.String()
}

type testEnv struct {
	t           *testing.T
	root        string
	configPath  string
	lockPath    string
	installDir  string
	stateDir    string
	registryDir string
	key         testKey
	cfg         Config
	trust       trust.Config
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	root := t.TempDir()
	key := newTestKey("test-key", 1)
	e := &testEnv{
		t:           t,
		root:        root,
		configPath:  filepath.Join(root, "config.yaml"),
		lockPath:    filepath.Join(root, "plugin.lock"),
		installDir:  filepath.Join(root, "plugins"),
		stateDir:    filepath.Join(root, "state"),
		registryDir: filepath.Join(root, "registry"),
		key:         key,
	}
	if err := os.MkdirAll(e.registryDir, 0o755); err != nil {
		t.Fatalf("MkdirAll registry: %v", err)
	}
	e.cfg = Config{
		Sources:    []SourceConfig{{Name: "local", Type: "directory", Path: e.registryDir}},
		InstallDir: e.installDir,
		StateDir:   e.stateDir,
		Channel:    "stable",
		Timeout:    "5s",
		Retries:    0,
	}
	e.trust = trust.Config{
		Keys:             []trust.Key{{ID: key.id, PublicKey: key.publicBase64()}},
		Lockfile:         e.lockPath,
		RequireSignature: true,
	}
	if err := os.WriteFile(e.configPath, []byte(testConfigBody(e)), 0o600); err != nil {
		t.Fatalf("WriteFile config: %v", err)
	}
	return e
}

func (e *testEnv) rewriteConfig() {
	e.t.Helper()
	if err := os.WriteFile(e.configPath, []byte(testConfigBody(e)), 0o600); err != nil {
		e.t.Fatalf("WriteFile config: %v", err)
	}
}

func (e *testEnv) options() Options {
	return Options{
		Config:     e.cfg,
		Trust:      e.trust,
		ConfigPath: e.configPath,
		Now:        deterministicNow,
	}
}

func (e *testEnv) manager() *Manager {
	e.t.Helper()
	m, err := New(e.options())
	if err != nil {
		e.t.Fatalf("New manager: %v", err)
	}
	e.t.Cleanup(m.Close)
	return m
}

func (e *testEnv) newRegistry() *testRegistry {
	return &testRegistry{t: e.t, dir: e.registryDir}
}

type testRegistry struct {
	t     *testing.T
	dir   string
	index Index
}

func (r *testRegistry) writeIndex() {
	r.t.Helper()
	r.index.Schema = IndexSchema
	data, err := jsonx.MarshalIndent(r.index)
	if err != nil {
		r.t.Fatalf("Marshal index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, "index.json"), append(data, '\n'), 0o600); err != nil {
		r.t.Fatalf("WriteFile index: %v", err)
	}
}

func (r *testRegistry) packageRef(name string) *Package {
	for i := range r.index.Packages {
		if r.index.Packages[i].Name == name {
			return &r.index.Packages[i]
		}
	}
	r.index.Packages = append(r.index.Packages, Package{Name: name})
	return &r.index.Packages[len(r.index.Packages)-1]
}

func manifestRef(name, version string) string {
	return fmt.Sprintf("packages/%s/%s/manifest.json", name, version)
}

func artifactRef(name, version, file string) string {
	return fmt.Sprintf("packages/%s/%s/%s", name, version, file)
}

// addWasm 发布一个已签名的原始 .wasm 版本。
func (r *testRegistry) addWasm(key testKey, name, version, scope, channel string, wasm []byte) Version {
	r.t.Helper()
	return r.addSigned(key, testManifest(name, version, scope), nil, artifactRef(name, version, "plugin.wasm"), wasm, wasm, nil, channel)
}

func (r *testRegistry) addSigned(key testKey, manifest plugin.Manifest, manifestBytes []byte, artifactRel string, artifactBytes, wasmForHash, archiveForHash []byte, channel string) Version {
	r.t.Helper()
	if manifestBytes == nil {
		data, err := jsonx.MarshalIndent(manifest)
		if err != nil {
			r.t.Fatalf("Marshal manifest: %v", err)
		}
		manifestBytes = append(data, '\n')
	}
	manRel := manifestRef(manifest.Name, manifest.Version)
	writeTestFile(r.t, filepath.Join(r.dir, filepath.FromSlash(manRel)), manifestBytes)
	if artifactRel == "" {
		artifactRel = artifactRef(manifest.Name, manifest.Version, "plugin.wasm")
	}
	writeTestFile(r.t, filepath.Join(r.dir, filepath.FromSlash(artifactRel)), artifactBytes)
	desc := trust.Descriptor{Name: manifest.Name, Version: manifest.Version, Source: string(manifest.Source)}
	signer, err := trust.NewSigner(key.id, key.private)
	if err != nil {
		r.t.Fatalf("NewSigner: %v", err)
	}
	entry, err := signer.SignDescriptor(desc, manifest, wasmForHash)
	if err != nil {
		r.t.Fatalf("SignDescriptor: %v", err)
	}
	ver := Version{
		Version:        manifest.Version,
		Source:         trust.SourceWASM,
		Channel:        channel,
		Manifest:       manRel,
		Artifact:       artifactRel,
		ManifestSHA256: entry.ManifestSHA256,
		ArtifactSHA256: entry.ArtifactSHA256,
		KeyID:          entry.KeyID,
		Signature:      entry.Signature,
	}
	if archiveForHash != nil {
		ver.ArchiveSHA256 = trust.HashBytes(archiveForHash)
	}
	pkg := r.packageRef(manifest.Name)
	pkg.Versions = append(pkg.Versions, ver)
	r.writeIndex()
	return ver
}

func (r *testRegistry) replaceVersion(name, version string, mutate func(*Version)) {
	r.t.Helper()
	for i := range r.index.Packages {
		if r.index.Packages[i].Name != name {
			continue
		}
		for j := range r.index.Packages[i].Versions {
			if r.index.Packages[i].Versions[j].Version == version {
				mutate(&r.index.Packages[i].Versions[j])
				r.writeIndex()
				return
			}
		}
	}
	r.t.Fatalf("version %s@%s not found", name, version)
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	return data
}

func writeZipArchive(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(files[name]); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

type tarTestEntry struct {
	Name     string
	Typeflag byte
	Data     []byte
	Linkname string
	Mode     int64
}

func writeTarGzArchive(t *testing.T, entries []tarTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		mode := entry.Mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{
			Name:     entry.Name,
			Typeflag: entry.Typeflag,
			Mode:     mode,
			Size:     int64(len(entry.Data)),
			Linkname: entry.Linkname,
		}
		if entry.Typeflag == tar.TypeSymlink || entry.Typeflag == tar.TypeLink {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", entry.Name, err)
		}
		if len(entry.Data) > 0 && entry.Typeflag != tar.TypeSymlink && entry.Typeflag != tar.TypeLink {
			if _, err := tw.Write(entry.Data); err != nil {
				t.Fatalf("tar write %s: %v", entry.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// minimalWasm 构造一个可被 plugin/wasm 编译的最小模块；tag 改变字节以产生
// 不同版本的制品哈希。
func minimalWasm(tag string) []byte {
	response := `{"schema":1,"effects":[]}`
	types := wasmVec(
		wasmFuncType([]byte{0x7f}, []byte{0x7f}),       // (i32)->i32 alloc
		wasmFuncType([]byte{0x7f, 0x7f}, []byte{0x7e}), // (i32,i32)->i64 handle
	)
	functions := wasmVec(wasmU32(0), wasmU32(1))
	memory := wasmVec([]byte{0x00, 0x01}) // 1 page no max
	exports := wasmVec(
		wasmExport("memory", 0x02, 0),
		wasmExport("alloc", 0x00, 0),
		wasmExport("handle", 0x00, 1),
	)
	allocBody := append(wasmU32(0), append([]byte{0x41}, appendSigned32(nil, 2048)...)...)
	allocBody = append(allocBody, 0x0b)
	packed := uint64(4096)<<32 | uint64(len(response))
	handleBody := append(wasmU32(0), append([]byte{0x42}, appendSigned64(nil, int64(packed))...)...)
	handleBody = append(handleBody, 0x0b)
	funcBody := func(body []byte) []byte {
		out := wasmU32(uint32(len(body)))
		return append(out, body...)
	}
	code := wasmVec(funcBody(allocBody), funcBody(handleBody))
	data := wasmVec(
		wasmDataSegment(4096, []byte(response)),
		wasmDataSegment(8192, []byte(tag)),
	)
	sections := [][]byte{
		wasmSection(1, types),
		wasmSection(3, functions),
		wasmSection(5, memory),
		wasmSection(7, exports),
		wasmSection(10, code),
		wasmSection(11, data),
	}
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, section := range sections {
		out = append(out, section...)
	}
	return out
}

func wasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, wasmU32(uint32(len(payload)))...)
	return append(out, payload...)
}

func wasmVec(items ...[]byte) []byte {
	out := wasmU32(uint32(len(items)))
	for _, item := range items {
		out = append(out, item...)
	}
	return out
}

func wasmFuncType(params, results []byte) []byte {
	out := []byte{0x60}
	out = append(out, wasmU32(uint32(len(params)))...)
	out = append(out, params...)
	out = append(out, wasmU32(uint32(len(results)))...)
	return append(out, results...)
}

func wasmExport(name string, kind byte, index uint32) []byte {
	out := wasmU32(uint32(len(name)))
	out = append(out, name...)
	out = append(out, kind)
	return append(out, wasmU32(index)...)
}

func wasmDataSegment(offset uint32, data []byte) []byte {
	out := []byte{0x00, 0x41}
	out = appendSigned32(out, int32(offset))
	out = append(out, 0x0b)
	out = append(out, wasmU32(uint32(len(data)))...)
	return append(out, data...)
}

func wasmU32(v uint32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func appendSigned32(dst []byte, v int32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func appendSigned64(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func assertBytesEqual(t *testing.T, label string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("%s changed:\ngot:  %q\nwant: %q", label, got, want)
	}
}

func hashBytesForTest(data []byte) string { return trust.HashBytes(data) }

func configExternalPlugins(t *testing.T, path string) []ExternalPlugin {
	t.Helper()
	entries, err := parseExternalPlugins(readTestFile(t, path))
	if err != nil {
		t.Fatalf("parseExternalPlugins: %v", err)
	}
	return entries
}

var _ = yaml.Node{}
