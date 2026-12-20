package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

const testAccount = "default/onebot/10001"

func testKeyring(t *testing.T, materialByte byte) *envelope.Keyring {
	t.Helper()
	ring, err := envelope.NewKeyring("k1", envelope.Key{ID: "k1", Material: bytes.Repeat([]byte{materialByte}, 32)})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return ring
}

func validComponent(id, name, kind, account, format string, records int, data []byte) Component {
	sum := sha256.Sum256(data)
	return Component{
		ID:      id,
		Name:    name,
		Kind:    kind,
		Account: account,
		Format:  format,
		Records: records,
		Size:    int64(len(data)),
		SHA256:  hex.EncodeToString(sum[:]),
	}
}

func testManifest(accounts []string, components ...Component) Manifest {
	return Manifest{
		Format:        Format,
		SchemaVersion: SchemaVersion,
		CreatedAt:     time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
		Tool:          ToolInfo{DistributionVersion: "2.8.0", FrameworkVersion: "v2.8.0", Commit: "abc"},
		Source:        SourceInfo{Backend: "file", StateFormat: "state/v1"},
		Accounts:      accounts,
		Components:    components,
	}
}

func writeRawManifestHeader(t *testing.T, w io.Writer, rawManifest []byte) {
	t.Helper()
	sum := sha256.Sum256(rawManifest)
	hdr, err := jsonx.Marshal(frameHeader{
		Type: "manifest", Length: int64(len(rawManifest)), SHA256: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		t.Fatalf("marshal manifest header: %v", err)
	}
	_, _ = io.WriteString(w, ArchiveMagic)
	_ = writeFrameHeader(w, hdr)
	_, _ = w.Write(rawManifest)
}

func TestBackupArchiveRoundTripManifestStreamingAndAtomicWrite(t *testing.T) {
	ctx := context.Background()
	expiry := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	fsmValue := []byte(`{"schema_version":1,"value":"值"}`)
	records := []StateRecord{
		{Namespace: testAccount + "/fsm", Key: "会话-键", Value: fsmValue, ExpiresAt: &expiry},
		{Namespace: testAccount + "/misc", Key: "empty", Value: nil},
		{Namespace: testAccount + "/acl", Key: "user:1", Value: []byte("allow")},
	}
	media := []MediaFile{{Path: "ab/cd/hash", Data: []byte("media-bytes"), Mode: 0o600}}
	manifest := testManifest([]string{testAccount}, Component{
		ID: testAccount + "/fsm", Name: "fsm", Kind: KindState, Account: testAccount,
		Format: StatePayloadFormat, Records: 2,
	}, Component{
		ID: testAccount + "/acl", Name: "acl", Kind: KindState, Account: testAccount,
		Format: StatePayloadFormat, Records: 1,
	}, Component{
		ID: "node/media", Name: "media", Kind: KindMedia, Format: MediaPayloadFormat, Records: 1,
		DefaultExcluded: true, IncludedBy: "--include-media",
	})
	manifest.Excluded = []ExcludedComponent{{Name: "rebuildable", Account: testAccount, Reason: "excluded", Flag: "--include-cache"}}
	entries := []ArchiveEntry{
		{
			Component: manifest.Components[0],
			Encode: func(w io.Writer) error {
				return EncodeStateRecords(ctx, w, AccountScope(testAccount), nil, records[:2])
			},
		},
		{
			Component: manifest.Components[1],
			Encode: func(w io.Writer) error {
				return EncodeStateRecords(ctx, w, AccountScope(testAccount), nil, records[2:])
			},
		},
		{
			Component: manifest.Components[2],
			Encode: func(w io.Writer) error {
				return EncodeMediaFiles(ctx, w, MediaScope(""), nil, media)
			},
		},
	}
	var buf bytes.Buffer
	if err := WriteArchive(&buf, manifest, entries); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	inspected, err := Inspect(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if inspected.Format != Format || inspected.SchemaVersion != SchemaVersion ||
		inspected.Source.Backend != "file" || inspected.Source.StateFormat != "state/v1" ||
		inspected.Tool.DistributionVersion != "2.8.0" || !inspected.CreatedAt.Equal(manifest.CreatedAt) {
		t.Fatalf("manifest metadata = %+v", inspected)
	}
	componentByID := make(map[string]Component, len(inspected.Components))
	for _, comp := range inspected.Components {
		componentByID[comp.ID] = comp
	}
	if len(inspected.Components) != 3 || componentByID[testAccount+"/fsm"].Records != 2 ||
		componentByID[testAccount+"/fsm"].SHA256 == "" || componentByID[testAccount+"/fsm"].Size == 0 ||
		componentByID["node/media"].IncludedBy != "--include-media" {
		t.Fatalf("manifest components = %+v", inspected.Components)
	}
	if inspected.Encryption.Enabled {
		t.Fatalf("plaintext manifest reports encryption enabled: %+v", inspected.Encryption)
	}
	report, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{})
	if err != nil {
		t.Fatalf("VerifyReader: %v", err)
	}
	if report.Encrypted || len(report.Components) != 3 || report.Components[0].Records != 1 || report.Components[1].Records != 2 {
		t.Fatalf("report = %+v", report)
	}
	decoded, err := DecodeReader(bytes.NewReader(buf.Bytes()), VerifyOptions{})
	if err != nil {
		t.Fatalf("DecodeReader: %v", err)
	}
	decodedByID := make(map[string]DecodedComponent, len(decoded.Components))
	for _, dc := range decoded.Components {
		decodedByID[dc.Component.ID] = dc
	}
	if len(decoded.Components) != 3 || len(decodedByID[testAccount+"/fsm"].StateRecords) != 2 ||
		len(decodedByID[testAccount+"/acl"].StateRecords) != 1 {
		t.Fatalf("decoded components = %+v", decoded.Components)
	}
	got := decodedByID[testAccount+"/fsm"].StateRecords
	if got[0].Key != "会话-键" || string(got[0].Value) != string(fsmValue) || got[0].ExpiresAt == nil || !got[0].ExpiresAt.Equal(expiry) {
		t.Fatalf("unicode TTL record round trip = %+v", got[0])
	}
	if got[1].Key != "empty" || got[1].Value == nil || len(got[1].Value) != 0 {
		t.Fatalf("empty record round trip = %+v", got[1])
	}
	if len(decodedByID["node/media"].MediaFiles) != 1 || string(decodedByID["node/media"].MediaFiles[0].Data) != "media-bytes" {
		t.Fatalf("media files = %+v", decodedByID["node/media"].MediaFiles)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "backup.rbk")
	if err := WriteFileAtomic(path, manifest, entries); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	if _, err := VerifyFile(path, VerifyOptions{}); err != nil {
		t.Fatalf("VerifyFile: %v", err)
	}
	entriesInDir, _ := os.ReadDir(dir)
	if len(entriesInDir) != 1 || entriesInDir[0].Name() != "backup.rbk" {
		t.Fatalf("atomic write left extra files: %v", entriesInDir)
	}
	// 取消 encode 不得留下目标/临时文件。
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	badPath := filepath.Join(dir, "canceled.rbk")
	err = WriteFileAtomic(badPath, manifest, []ArchiveEntry{{
		Component: validComponent(testAccount+"/fsm", "fsm", KindState, testAccount, StatePayloadFormat, 0, nil),
		Encode: func(w io.Writer) error {
			return EncodeStateRecords(canceled, w, AccountScope(testAccount), nil, nil)
		},
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled WriteFileAtomic error = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(badPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled archive was created: %v", statErr)
	}
	entriesInDir, _ = os.ReadDir(dir)
	if len(entriesInDir) != 1 {
		t.Fatalf("canceled write leaked files: %v", entriesInDir)
	}
}

func makePlainArchive(t *testing.T) []byte {
	t.Helper()
	ctx := context.Background()
	data := []byte("hello")
	var payload bytes.Buffer
	if err := EncodeStateRecords(ctx, &payload, AccountScope(testAccount), nil, []StateRecord{
		{Namespace: testAccount + "/misc", Key: "k", Value: data},
	}); err != nil {
		t.Fatalf("EncodeStateRecords: %v", err)
	}
	comp := validComponent(testAccount+"/misc", "misc", KindState, testAccount, StatePayloadFormat, 1, payload.Bytes())
	var buf bytes.Buffer
	if err := WriteArchive(&buf, testManifest([]string{testAccount}, comp), []ArchiveEntry{{
		Component: comp, Data: payload.Bytes(),
	}}); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	return buf.Bytes()
}

func TestBackupVerifyDetectsTamperTruncateChecksumMissingAndVersion(t *testing.T) {
	valid := makePlainArchive(t)
	if _, err := VerifyReader(bytes.NewReader(valid), VerifyOptions{}); err != nil {
		t.Fatalf("valid archive failed verify: %v", err)
	}
	t.Run("magic", func(t *testing.T) {
		bad := append([]byte(nil), valid...)
		bad[0] ^= 0xff
		if _, err := VerifyReader(bytes.NewReader(bad), VerifyOptions{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("bad magic error = %v, want ErrCorrupt", err)
		}
	})
	t.Run("payload-tamper-checksum-mismatch", func(t *testing.T) {
		bad := bytes.Replace(valid, []byte("aGVsbG8="), []byte("aGVsbG9="), 1)
		if bytes.Equal(bad, valid) {
			t.Fatal("test archive did not contain expected base64 payload")
		}
		if _, err := VerifyReader(bytes.NewReader(bad), VerifyOptions{}); !errors.Is(err, ErrChecksumMismatch) {
			t.Fatalf("tampered payload error = %v, want ErrChecksumMismatch", err)
		}
	})
	t.Run("manifest-tamper-checksum-mismatch", func(t *testing.T) {
		bad := bytes.Replace(valid, []byte(`"state/v1"`), []byte(`"state/v2"`), 1)
		if bytes.Equal(bad, valid) {
			t.Fatal("test archive manifest missing state/v1")
		}
		if _, err := VerifyReader(bytes.NewReader(bad), VerifyOptions{}); !errors.Is(err, ErrChecksumMismatch) {
			t.Fatalf("tampered manifest error = %v, want ErrChecksumMismatch", err)
		}
	})
	t.Run("truncated", func(t *testing.T) {
		for _, n := range []int{4, len(ArchiveMagic) + 5, len(valid) / 2, len(valid) - 1} {
			if n >= len(valid) {
				continue
			}
			_, err := VerifyReader(bytes.NewReader(valid[:n]), VerifyOptions{})
			if !errors.Is(err, ErrTruncated) {
				t.Fatalf("truncate at %d error = %v, want ErrTruncated", n, err)
			}
		}
	})
	t.Run("trailing-bytes", func(t *testing.T) {
		bad := append(append([]byte(nil), valid...), 'x')
		if _, err := VerifyReader(bytes.NewReader(bad), VerifyOptions{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("trailing bytes error = %v, want ErrCorrupt", err)
		}
	})
	t.Run("unsupported-manifest-version", func(t *testing.T) {
		man := testManifest([]string{testAccount})
		man.SchemaVersion = SchemaVersion + 1
		raw, err := jsonx.Marshal(man)
		if err != nil {
			t.Fatalf("marshal manifest: %v", err)
		}
		var buf bytes.Buffer
		writeRawManifestHeader(t, &buf, raw)
		if _, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{}); !errors.Is(err, ErrUnsupportedVersion) {
			t.Fatalf("version error = %v, want ErrUnsupportedVersion", err)
		}
	})
	t.Run("missing-component", func(t *testing.T) {
		man := testManifest([]string{testAccount},
			Component{ID: testAccount + "/fsm", Name: "fsm", Kind: KindState, Account: testAccount, Format: StatePayloadFormat, SHA256: strings.Repeat("0", 64)},
		)
		raw, _ := jsonx.Marshal(man)
		var buf bytes.Buffer
		writeRawManifestHeader(t, &buf, raw)
		rolling := sha256.Sum256(raw)
		// 直接写 end 帧（components=1）：期望组件帧但看到 end -> ErrMissingComponent。
		end, _ := jsonx.Marshal(endFrame{Type: "end", Components: 1, SHA256: hex.EncodeToString(rolling[:])})
		_ = writeFrameHeader(&buf, end)
		if _, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{}); !errors.Is(err, ErrMissingComponent) {
			t.Fatalf("missing component error = %v, want ErrMissingComponent", err)
		}
	})
	t.Run("component-checksum-mismatch", func(t *testing.T) {
		man := testManifest([]string{testAccount},
			Component{ID: testAccount + "/fsm", Name: "fsm", Kind: KindState, Account: testAccount, Format: StatePayloadFormat, SHA256: strings.Repeat("0", 64)},
		)
		raw, _ := jsonx.Marshal(man)
		var buf bytes.Buffer
		writeRawManifestHeader(t, &buf, raw)
		hdr, _ := jsonx.Marshal(frameHeader{Type: "component", ID: testAccount + "/fsm", Length: 0, SHA256: strings.Repeat("0", 64)})
		_ = writeFrameHeader(&buf, hdr)
		if _, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{}); !errors.Is(err, ErrChecksumMismatch) {
			t.Fatalf("component checksum mismatch error = %v, want ErrChecksumMismatch", err)
		}
	})
	t.Run("record-count-mismatch", func(t *testing.T) {
		man := testManifest([]string{testAccount},
			validComponent(testAccount+"/fsm", "fsm", KindState, testAccount, StatePayloadFormat, 5, nil),
		)
		raw, _ := jsonx.Marshal(man)
		var buf bytes.Buffer
		writeRawManifestHeader(t, &buf, raw)
		sum := sha256.Sum256(nil)
		hdr, _ := jsonx.Marshal(frameHeader{Type: "component", ID: testAccount + "/fsm", Length: 0, SHA256: hex.EncodeToString(sum[:])})
		_ = writeFrameHeader(&buf, hdr)
		rolling := sha256.New()
		rolling.Write(raw)
		end, _ := jsonx.Marshal(endFrame{Type: "end", Components: 1, SHA256: hex.EncodeToString(rolling.Sum(nil))})
		_ = writeFrameHeader(&buf, end)
		_, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{})
		if !errors.Is(err, ErrRecordCountMismatch) || !errors.Is(err, ErrCorrupt) {
			t.Fatalf("count mismatch error = %v, want ErrRecordCountMismatch+ErrCorrupt", err)
		}
	})
}

func TestBackupEncryptedArchiveWrongKeyCorruptAndNoPlaintext(t *testing.T) {
	ctx := context.Background()
	ring := testKeyring(t, 0x22)
	const sentinel = "TOP-SECRET-STATE-VALUE-428"
	secretValue := []byte(`{"schema_version":1,"value":"` + sentinel + `"}`)
	scope := AccountScope(testAccount)
	comp := Component{
		ID: testAccount + "/fsm", Name: "fsm", Kind: KindState, Account: testAccount,
		Format: StatePayloadFormat, Records: 1, Encryption: EncryptionMetadata(scope, ring),
	}
	manifest := testManifest([]string{testAccount}, comp)
	manifest.Encryption = EncryptionSummary{Enabled: true, Algorithm: EncryptionAlgorithm, KeyIDs: []string{"k1"}}
	entries := []ArchiveEntry{{
		Component: comp,
		Encode: func(w io.Writer) error {
			return EncodeStateRecords(ctx, w, scope, ring, []StateRecord{
				{Namespace: testAccount + "/fsm", Key: "secret", Value: secretValue},
			})
		},
	}}
	var buf bytes.Buffer
	if err := WriteArchive(&buf, manifest, entries); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	raw := buf.Bytes()
	if bytes.Contains(raw, []byte(sentinel)) {
		t.Fatal("encrypted archive contains plaintext sentinel")
	}
	if bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString([]byte(sentinel)))) {
		t.Fatal("encrypted archive contains base64-encoded plaintext sentinel")
	}
	if bytes.Contains(raw, bytes.Repeat([]byte{0x22}, 16)) || strings.Contains(string(raw), "TOP-SECRET") {
		t.Fatal("encrypted archive leaked key/value material")
	}
	inspected, err := Inspect(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if !inspected.Encryption.Enabled || inspected.Encryption.Algorithm != EncryptionAlgorithm ||
		inspected.Components[0].Encryption == nil || inspected.Components[0].Encryption.Scope != scope ||
		len(inspected.Components[0].Encryption.KeyIDs) != 1 || inspected.Components[0].Encryption.KeyIDs[0] != "k1" {
		t.Fatalf("encryption metadata = %+v / %+v", inspected.Encryption, inspected.Components[0].Encryption)
	}
	report, err := VerifyReader(bytes.NewReader(raw), VerifyOptions{Keyring: ring})
	if err != nil || !report.Encrypted || report.Components[0].Records != 1 {
		t.Fatalf("VerifyReader with correct key = (%+v, %v)", report, err)
	}
	decoded, err := DecodeReader(bytes.NewReader(raw), VerifyOptions{Keyring: ring})
	if err != nil || len(decoded.Components[0].StateRecords) != 1 || string(decoded.Components[0].StateRecords[0].Value) != string(secretValue) {
		t.Fatalf("DecodeReader with correct key = (%+v, %v)", decoded, err)
	}
	if _, err := VerifyReader(bytes.NewReader(raw), VerifyOptions{}); !errors.Is(err, envelope.ErrNoKey) {
		t.Fatalf("verify without keyring = %v, want ErrNoKey", err)
	}
	wrongKey := testKeyring(t, 0x33)
	if _, err := VerifyReader(bytes.NewReader(raw), VerifyOptions{Keyring: wrongKey}); !errors.Is(err, envelope.ErrWrongKey) {
		t.Fatalf("verify with wrong key = %v, want ErrWrongKey", err)
	}
	unknownRing, err := envelope.NewKeyring("k9", envelope.Key{ID: "k9", Material: bytes.Repeat([]byte{0x44}, 32)})
	if err != nil {
		t.Fatalf("NewKeyring k9: %v", err)
	}
	if _, err := VerifyReader(bytes.NewReader(raw), VerifyOptions{Keyring: unknownRing}); !errors.Is(err, envelope.ErrUnknownKey) {
		t.Fatalf("verify with unknown key id = %v, want ErrUnknownKey", err)
	}
	if _, err := VerifyReader(bytes.NewReader(makePlainArchive(t)), VerifyOptions{RejectPlaintext: true}); !errors.Is(err, envelope.ErrPlaintext) {
		t.Fatalf("verify plaintext with RejectPlaintext = %v, want ErrPlaintext", err)
	}

	// 构造校验和有效但密文损坏的归档：验证必须返回 typed ErrCorrupt。
	sealed, err := ring.Seal(scope, []byte(`{"namespace":"`+testAccount+`/fsm","key":"k","value":"aGk="}`))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	damaged := append([]byte(nil), sealed...)
	damaged[len(damaged)-1] ^= 0xff
	line, _ := jsonx.Marshal(sealedLine{Schema: 1, Sealed: base64.StdEncoding.EncodeToString(damaged)})
	damagedPayload := append(line, '\n')
	compDamaged := Component{
		ID: testAccount + "/fsm", Name: "fsm", Kind: KindState, Account: testAccount,
		Format: StatePayloadFormat, Records: 1, Encryption: EncryptionMetadata(scope, ring),
	}
	manDamaged := testManifest([]string{testAccount}, compDamaged)
	manDamaged.Encryption = EncryptionSummary{Enabled: true, Algorithm: EncryptionAlgorithm, KeyIDs: []string{"k1"}}
	var damagedBuf bytes.Buffer
	if err := WriteArchive(&damagedBuf, manDamaged, []ArchiveEntry{{
		Component: compDamaged, Data: damagedPayload,
	}}); err != nil {
		t.Fatalf("WriteArchive damaged: %v", err)
	}
	if _, err := VerifyReader(bytes.NewReader(damagedBuf.Bytes()), VerifyOptions{Keyring: ring}); !errors.Is(err, envelope.ErrCorrupt) {
		t.Fatalf("verify damaged ciphertext = %v, want ErrCorrupt", err)
	}
}

func TestBackupManifestValidationScopeAndMediaPathSafety(t *testing.T) {
	base := testManifest([]string{testAccount}, Component{
		ID: testAccount + "/fsm", Name: "fsm", Kind: KindState, Account: testAccount,
		Format: StatePayloadFormat, SHA256: strings.Repeat("a", 64),
	})
	if err := base.Validate(); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Manifest)
		want   error
	}{
		{"format", func(m *Manifest) { m.Format = "other" }, ErrUnsupportedVersion},
		{"version", func(m *Manifest) { m.SchemaVersion = 99 }, ErrUnsupportedVersion},
		{"missing-source", func(m *Manifest) { m.Source.Backend = "" }, ErrCorrupt},
		{"bad-sha", func(m *Manifest) { m.Components[0].SHA256 = "xyz" }, ErrInvalidComponent},
		{"unknown-kind", func(m *Manifest) { m.Components[0].Kind = "weird" }, ErrInvalidComponent},
		{"media-account", func(m *Manifest) {
			m.Components = []Component{{ID: "node/media", Name: "media", Kind: KindMedia, Account: testAccount, Format: MediaPayloadFormat, SHA256: strings.Repeat("a", 64)}}
		}, ErrInvalidComponent},
		{"encryption-disabled-with-component", func(m *Manifest) {
			m.Components[0].Encryption = &ComponentEncryption{Algorithm: EncryptionAlgorithm, Scope: AccountScope(testAccount)}
		}, ErrCorrupt},
		{"encryption-scope-mismatch", func(m *Manifest) {
			m.Encryption.Enabled = true
			m.Encryption.Algorithm = EncryptionAlgorithm
			m.Components[0].Encryption = &ComponentEncryption{Algorithm: EncryptionAlgorithm, Scope: "backup:other/plat/acct"}
		}, ErrScopeViolation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			man := CloneManifest(base)
			tc.mutate(&man)
			if err := man.Validate(); !errors.Is(err, tc.want) {
				t.Fatalf("Validate error = %v, want %v", err, tc.want)
			}
		})
	}

	ctx := context.Background()
	payload := func(t *testing.T, record StateRecord, account string) []byte {
		t.Helper()
		var buf bytes.Buffer
		if err := EncodeStateRecords(ctx, &buf, AccountScope(account), nil, []StateRecord{record}); err != nil {
			t.Fatalf("EncodeStateRecords: %v", err)
		}
		return buf.Bytes()
	}
	t.Run("cross-account-scope-violation", func(t *testing.T) {
		other := "other/plat/999"
		comp := validComponent(testAccount+"/fsm", "fsm", KindState, testAccount, StatePayloadFormat, 1,
			payload(t, StateRecord{Namespace: other + "/fsm", Key: "k", Value: []byte("v")}, testAccount))
		man := testManifest([]string{testAccount, other}, comp)
		var buf bytes.Buffer
		if err := WriteArchive(&buf, man, []ArchiveEntry{{Component: comp, Data: payload(t, StateRecord{Namespace: other + "/fsm", Key: "k", Value: []byte("v")}, testAccount)}}); err != nil {
			t.Fatalf("WriteArchive: %v", err)
		}
		if _, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{}); !errors.Is(err, ErrScopeViolation) {
			t.Fatalf("verify cross-account namespace = %v, want ErrScopeViolation", err)
		}
	})
	t.Run("unsafe-media-path-encode", func(t *testing.T) {
		if err := EncodeMediaFiles(ctx, io.Discard, MediaScope(""), nil, []MediaFile{{Path: "../escape", Data: []byte("x")}}); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("EncodeMediaFiles unsafe path = %v, want ErrUnsafePath", err)
		}
	})
	t.Run("unsafe-media-path-decode", func(t *testing.T) {
		line := []byte(`{"schema":0,"path":"../escape","data":"eA==","mode":384}` + "\n")
		comp := validComponent("node/media", "media", KindMedia, "", MediaPayloadFormat, 1, line)
		man := testManifest(nil, comp)
		var buf bytes.Buffer
		if err := WriteArchive(&buf, man, []ArchiveEntry{{Component: comp, Data: line}}); err != nil {
			t.Fatalf("WriteArchive media: %v", err)
		}
		if _, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{}); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("verify unsafe media path = %v, want ErrUnsafePath", err)
		}
	})
	for _, bad := range []string{"", "../x", "a/../../b", "/abs", "a\\b", "C:/x", "a//b", "./a", "a/."} {
		if err := ValidateRelativePath(bad); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("ValidateRelativePath(%q) = %v, want ErrUnsafePath", bad, err)
		}
	}
	for _, ok := range []string{"index.json", "ab/cd/hash", "a-b_c.d"} {
		if err := ValidateRelativePath(ok); err != nil {
			t.Fatalf("ValidateRelativePath(%q) = %v, want nil", ok, err)
		}
	}
}

// TestBackupVerifyRejectsUnlistedForeignNamespace 是 #535 回归：归档组件中的
// 任意状态记录必须位于组件账号作用域 <account>/ 内；不仅 manifest 中列出的其它
// 账号，未列出的第三方 namespace 与同前缀兄弟账号（default/onebot/100012/...）
// 也必须返回 ErrScopeViolation（Verify/Decode 均拒绝，明文与加密记录一致）。
func TestBackupVerifyRejectsUnlistedForeignNamespace(t *testing.T) {
	ctx := context.Background()
	payload := func(t *testing.T, ns, account string) []byte {
		t.Helper()
		var buf bytes.Buffer
		if err := EncodeStateRecords(ctx, &buf, AccountScope(account), nil, []StateRecord{
			{Namespace: ns, Key: "k", Value: []byte("v")},
		}); err != nil {
			t.Fatalf("EncodeStateRecords: %v", err)
		}
		return buf.Bytes()
	}
	cases := []struct {
		name     string
		ns       string
		accounts []string
	}{
		{name: "unlisted_foreign_account", ns: "other/platform/other/fsm", accounts: []string{testAccount}},
		{name: "listed_foreign_account", ns: "other/platform/999/fsm", accounts: []string{testAccount, "other/platform/999"}},
		{name: "sibling_prefix_account", ns: testAccount + "2/fsm", accounts: []string{testAccount}},
		{name: "bare_namespace", ns: "fsm", accounts: []string{testAccount}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := payload(t, tc.ns, testAccount)
			comp := validComponent(testAccount+"/fsm", "fsm", KindState, testAccount, StatePayloadFormat, 1, data)
			man := testManifest(tc.accounts, comp)
			var buf bytes.Buffer
			if err := WriteArchive(&buf, man, []ArchiveEntry{{Component: comp, Data: data}}); err != nil {
				t.Fatalf("WriteArchive: %v", err)
			}
			if _, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{}); !errors.Is(err, ErrScopeViolation) {
				t.Fatalf("VerifyReader error = %v, want ErrScopeViolation", err)
			}
			if _, err := DecodeReader(bytes.NewReader(buf.Bytes()), VerifyOptions{}); !errors.Is(err, ErrScopeViolation) {
				t.Fatalf("DecodeReader error = %v, want ErrScopeViolation", err)
			}
		})
	}

	t.Run("encrypted_unlisted_foreign_namespace", func(t *testing.T) {
		ring := testKeyring(t, 0x2a)
		scope := AccountScope(testAccount)
		var data bytes.Buffer
		if err := EncodeStateRecords(ctx, &data, scope, ring, []StateRecord{
			{Namespace: "other/platform/other/fsm", Key: "k", Value: []byte("v")},
		}); err != nil {
			t.Fatalf("EncodeStateRecords encrypted: %v", err)
		}
		comp := validComponent(testAccount+"/fsm", "fsm", KindState, testAccount, StatePayloadFormat, 1, data.Bytes())
		comp.Encryption = EncryptionMetadata(scope, ring)
		man := testManifest([]string{testAccount}, comp)
		man.Encryption = EncryptionSummary{Enabled: true, Algorithm: EncryptionAlgorithm, KeyIDs: []string{ring.ActiveKeyID()}}
		var buf bytes.Buffer
		if err := WriteArchive(&buf, man, []ArchiveEntry{{Component: comp, Data: data.Bytes()}}); err != nil {
			t.Fatalf("WriteArchive encrypted: %v", err)
		}
		if _, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{Keyring: ring}); !errors.Is(err, ErrScopeViolation) {
			t.Fatalf("VerifyReader encrypted error = %v, want ErrScopeViolation", err)
		}
		if _, err := DecodeReader(bytes.NewReader(buf.Bytes()), VerifyOptions{Keyring: ring}); !errors.Is(err, ErrScopeViolation) {
			t.Fatalf("DecodeReader encrypted error = %v, want ErrScopeViolation", err)
		}
	})
}

func TestBackupPayloadErrorsLimitsAndContextCancellation(t *testing.T) {
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := EncodeStateRecords(canceled, io.Discard, "backup:x", nil, []StateRecord{{Namespace: "n", Key: "k", Value: []byte("v")}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled EncodeStateRecords = %v, want context.Canceled", err)
	}
	if err := EncodeStateRecords(ctx, io.Discard, "", nil, []StateRecord{{Namespace: "", Key: "k"}}); err == nil {
		t.Fatal("invalid namespace accepted")
	}
	// 损坏 JSON 行 -> ErrCorrupt。
	badLine := []byte("{not-json}\n")
	comp := validComponent(testAccount+"/fsm", "fsm", KindState, testAccount, StatePayloadFormat, 1, badLine)
	var buf bytes.Buffer
	if err := WriteArchive(&buf, testManifest([]string{testAccount}, comp), []ArchiveEntry{{Component: comp, Data: badLine}}); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	if _, err := VerifyReader(bytes.NewReader(buf.Bytes()), VerifyOptions{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("verify invalid JSON line = %v, want ErrCorrupt", err)
	}
	// 行大小上限。
	longLine := []byte(`{"schema":0,"namespace":"` + testAccount + `/fsm","key":"k","value":"` + strings.Repeat("A", 128) + `"}` + "\n")
	compLong := validComponent(testAccount+"/fsm", "fsm", KindState, testAccount, StatePayloadFormat, 1, longLine)
	var longBuf bytes.Buffer
	if err := WriteArchive(&longBuf, testManifest([]string{testAccount}, compLong), []ArchiveEntry{{Component: compLong, Data: longLine}}); err != nil {
		t.Fatalf("WriteArchive long: %v", err)
	}
	if _, err := VerifyReader(bytes.NewReader(longBuf.Bytes()), VerifyOptions{MaxLineBytes: 32}); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("verify over line limit = %v, want ErrRecordTooLarge", err)
	}
}

func TestBackupMediaRestoreAtomicRefusalAndRecovery(t *testing.T) {
	files := []MediaFile{
		{Path: "index.json", Data: []byte(`{"v":1}`), Mode: 0o600},
		{Path: "ab/cd/hash", Data: []byte("payload"), Mode: 0o600},
	}
	target := filepath.Join(t.TempDir(), "media")
	if err := RestoreMediaDir(target, files, false); err != nil {
		t.Fatalf("RestoreMediaDir empty: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "ab", "cd", "hash")); err != nil || string(data) != "payload" {
		t.Fatalf("restored media = (%q, %v)", data, err)
	}
	if err := RestoreMediaDir(filepath.Join(t.TempDir(), "unsafe"), []MediaFile{{Path: "../escape", Data: []byte("x")}}, false); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("RestoreMediaDir unsafe path = %v, want ErrUnsafePath", err)
	}
	// 非空目标默认拒绝且原内容不变。
	if err := RestoreMediaDir(target, []MediaFile{{Path: "new", Data: []byte("new")}}, false); !errors.Is(err, ErrTargetNotEmpty) {
		t.Fatalf("non-empty restore error = %v, want ErrTargetNotEmpty", err)
	}
	if data, _ := os.ReadFile(filepath.Join(target, "ab", "cd", "hash")); string(data) != "payload" {
		t.Fatalf("refused restore changed target: %q", data)
	}
	// 注入激活 rename 失败：旧目标保留、新 staging 清理。
	base := filepath.Dir(target)
	stagePrefix := "." + filepath.Base(target) + ".restore-stage-"
	renameCalls := 0
	_ = stagePrefix
	err := restoreMediaDirWithRename(target, []MediaFile{{Path: "replacement", Data: []byte("r")}}, true, func(oldPath, newPath string) error {
		renameCalls++
		if renameCalls == 2 {
			return errors.New("injected rename failure")
		}
		return os.Rename(oldPath, newPath)
	})
	if err == nil {
		t.Fatal("media overwrite with injected rename failure succeeded")
	}
	if data, err := os.ReadFile(filepath.Join(target, "ab", "cd", "hash")); err != nil || string(data) != "payload" {
		t.Fatalf("old media target after failed overwrite = (%q, %v)", data, err)
	}
	entries, _ := os.ReadDir(base)
	baseName := filepath.Base(target)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "."+baseName+".restore-stage-") ||
			strings.HasPrefix(entry.Name(), "."+baseName+".restore-old-") ||
			entry.Name() == "."+baseName+".remilia-media-restore.json" {
			t.Fatalf("failed media restore leaked %s", entry.Name())
		}
	}
	if err := RestoreMediaDir(target, []MediaFile{{Path: "replacement", Data: []byte("r")}}, true); err != nil {
		t.Fatalf("media overwrite retry: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "replacement")); err != nil || string(data) != "r" {
		t.Fatalf("media overwrite target = (%q, %v)", data, err)
	}
	if _, err := os.Stat(filepath.Join(target, "ab", "cd", "hash")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old media file still present after overwrite: %v", err)
	}
}

func TestBackupLargeCorpusStreamingRepeatedWritesCleanup(t *testing.T) {
	ctx := context.Background()
	const records = 3000
	items := make([]StateRecord, 0, records)
	for i := range records {
		items = append(items, StateRecord{
			Namespace: testAccount + "/fsm",
			Key:       fmt.Sprintf("key-%05d", i),
			Value:     []byte(`{"schema_version":1,"value":"` + strings.Repeat(string(rune('a'+i%26)), 64) + `"}`),
		})
	}
	payload := &bytes.Buffer{}
	if err := EncodeStateRecords(ctx, payload, AccountScope(testAccount), nil, items); err != nil {
		t.Fatalf("EncodeStateRecords large: %v", err)
	}
	comp := validComponent(testAccount+"/fsm", "fsm", KindState, testAccount, StatePayloadFormat, records, payload.Bytes())
	man := testManifest([]string{testAccount}, comp)
	dir := t.TempDir()
	for run := range 3 {
		path := filepath.Join(dir, fmt.Sprintf("large-%d.rbk", run))
		if err := WriteFileAtomic(path, man, []ArchiveEntry{{
			Component: comp,
			Encode: func(w io.Writer) error {
				return EncodeStateRecords(ctx, w, AccountScope(testAccount), nil, items)
			},
		}}); err != nil {
			t.Fatalf("WriteFileAtomic run %d: %v", run, err)
		}
		report, err := VerifyFile(path, VerifyOptions{})
		if err != nil {
			t.Fatalf("VerifyFile run %d: %v", run, err)
		}
		if len(report.Components) != 1 || report.Components[0].Records != records {
			t.Fatalf("verify run %d report = %+v", run, report)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir archive dir: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("repeated atomic writes leaked temp files: %v", entries)
	}
	// 编码失败必须清理临时归档文件且不留下目标。
	encodeErr := errors.New("injected encode failure")
	badPath := filepath.Join(dir, "bad.rbk")
	err = WriteFileAtomic(badPath, man, []ArchiveEntry{{
		Component: comp,
		Encode: func(w io.Writer) error {
			_, _ = w.Write([]byte("partial"))
			return encodeErr
		},
	}})
	if !errors.Is(err, encodeErr) {
		t.Fatalf("WriteFileAtomic encode failure = %v, want injected error", err)
	}
	if _, statErr := os.Stat(badPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed atomic write created target: %v", statErr)
	}
	entries, _ = os.ReadDir(dir)
	if len(entries) != 3 {
		t.Fatalf("failed atomic write leaked temp file: %v", entries)
	}
}

// BenchmarkBackupArchiveStreaming 测量 5000 条状态记录（单并发）的归档写入/校验吞吐，
// 仅用于趋势观察，不作为正确性门禁。
func BenchmarkBackupArchiveStreaming(b *testing.B) {
	ctx := context.Background()
	items := make([]StateRecord, 0, 5000)
	for i := range 5000 {
		items = append(items, StateRecord{
			Namespace: testAccount + "/fsm",
			Key:       fmt.Sprintf("key-%05d", i),
			Value:     []byte(`{"schema_version":1,"value":"` + strings.Repeat("v", 64) + `"}`),
		})
	}
	comp := Component{
		ID: testAccount + "/fsm", Name: "fsm", Kind: KindState, Account: testAccount,
		Format: StatePayloadFormat, Records: 5000,
	}
	man := testManifest([]string{testAccount}, comp)
	b.ReportAllocs()
	for b.Loop() {
		var buf bytes.Buffer
		if err := WriteArchive(&buf, man, []ArchiveEntry{{
			Component: comp,
			Encode: func(w io.Writer) error {
				return EncodeStateRecords(ctx, w, AccountScope(testAccount), nil, items)
			},
		}}); err != nil {
			b.Fatalf("WriteArchive: %v", err)
		}
		if _, err := VerifyReader(&buf, VerifyOptions{}); err != nil {
			b.Fatalf("VerifyReader: %v", err)
		}
	}
}

func TestBackupMediaRecoveryRollbackThenRestore(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "media")
	old := filepath.Join(base, ".media.restore-old-crash")
	stage := filepath.Join(base, ".media.restore-stage-crash")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "old"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	rawJournal, _ := jsonx.Marshal(mediaJournal{
		Phase: replacePhaseOldMoved, Target: target, Stage: stage, Old: old, HadTarget: true,
	})
	if err := os.WriteFile(mediaJournalPath(target), rawJournal, 0o600); err != nil {
		t.Fatal(err)
	}
	// 首次调用恢复并回滚旧目标，随后因目标非空且 overwrite=false 拒绝。
	if err := RestoreMediaDir(target, []MediaFile{{Path: "new", Data: []byte("new")}}, false); !errors.Is(err, ErrTargetNotEmpty) {
		t.Fatalf("recovery rollback then non-empty restore = %v, want ErrTargetNotEmpty", err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "old")); err != nil || string(data) != "old" {
		t.Fatalf("recovered old target = (%q, %v)", data, err)
	}
	for _, p := range []string{stage, old, mediaJournalPath(target)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("media recovery left %s: %v", p, err)
		}
	}
	if err := RestoreMediaDir(target, []MediaFile{{Path: "new", Data: []byte("new")}}, true); err != nil {
		t.Fatalf("overwrite after recovery: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "new")); err != nil || string(data) != "new" {
		t.Fatalf("new media = (%q, %v)", data, err)
	}
}
