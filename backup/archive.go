package backup

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

const (
	// MaxManifestBytes 限制 manifest 帧大小，避免恶意长度耗尽内存。
	MaxManifestBytes = 64 << 20
	maxHeaderLine    = 1 << 20
)

type frameHeader struct {
	Type   string `json:"type"`
	ID     string `json:"id,omitempty"`
	Length int64  `json:"length"`
	SHA256 string `json:"sha256,omitempty"`
}

type endFrame struct {
	Type       string `json:"type"`
	Components int    `json:"components"`
	SHA256     string `json:"sha256"`
}

// ArchiveEntry 是一个待写入归档的组件 payload。
//
// Data、Open、Encode 三选一：Encode 将 payload（通常为 EncodeStateRecords/
// EncodeMediaFiles 的调用）流式写入；WriteArchive 会先 spool 到临时文件计算
// size/sha256，再流式写入归档，避免大 payload 全部驻留内存。Size/SHA256
// 由 WriteArchive 计算并覆盖。
type ArchiveEntry struct {
	Component Component
	Data      []byte
	Open      func() (io.ReadCloser, error)
	Encode    func(io.Writer) error
}

// VerifyOptions 控制归档校验/解密策略。
type VerifyOptions struct {
	// Keyring 提供信封加密解密材料；加密归档必须提供。
	Keyring *envelope.Keyring
	// RejectPlaintext 为 true 时拒绝任何未加密组件（严格加密策略）。
	RejectPlaintext bool
	// MaxLineBytes 限制单行大小；<=0 使用 DefaultMaxLineBytes。
	MaxLineBytes int
	// CurrentFrameworkVersion 是执行读取/恢复的当前 framework 版本（#766）。
	// 可用于拒绝由更新 framework 创建的归档；为空表示不检查（库调用方兼容）。
	CurrentFrameworkVersion string
}

// ComponentReport 是单个组件的校验结果。
type ComponentReport struct {
	Component Component `json:"component"`
	Records   int       `json:"records"`
	Encrypted bool      `json:"encrypted"`
}

// VerifyReport 是 verify 的结构化结果。
type VerifyReport struct {
	Manifest   Manifest          `json:"manifest"`
	Components []ComponentReport `json:"components"`
	Encrypted  bool              `json:"encrypted"`
}

// DecodedComponent 是解码后的组件数据。
type DecodedComponent struct {
	Component    Component
	StateRecords []StateRecord
	MediaFiles   []MediaFile
}

// Archive 是完整解码并校验通过的归档。
type Archive struct {
	Manifest   Manifest
	Components []DecodedComponent
}

// WriteArchive 编码 manifest 并流式写出完整归档到 w。
func WriteArchive(w io.Writer, manifest Manifest, entries []ArchiveEntry) error {
	if w == nil {
		return errors.New("backup: writer is required")
	}
	man := CloneManifest(manifest)
	man.Normalize()
	items := append([]ArchiveEntry(nil), entries...)
	sort.Slice(items, func(i, j int) bool { return items[i].Component.ID < items[j].Component.ID })
	var spoolDir string
	defer func() {
		if spoolDir != "" {
			_ = os.RemoveAll(spoolDir)
		}
	}()
	type spooled struct {
		entry ArchiveEntry
		comp  Component
		size  int64
		sha   string
		data  []byte
		path  string
	}
	prepared := make([]spooled, 0, len(items))
	man.Components = make([]Component, 0, len(items))
	for _, entry := range items {
		comp := entry.Component
		var (
			size int64
			sha  string
			data []byte
			path string
		)
		switch {
		case entry.Encode != nil:
			if spoolDir == "" {
				dir, err := os.MkdirTemp("", "remilia-backup-spool-*")
				if err != nil {
					return fmt.Errorf("backup: create spool dir: %w", err)
				}
				spoolDir = dir
			}
			file, err := os.CreateTemp(spoolDir, "component-*")
			if err != nil {
				return fmt.Errorf("backup: spool component %q: %w", comp.ID, err)
			}
			path = file.Name()
			h := sha256.New()
			encodeErr := entry.Encode(io.MultiWriter(file, h))
			var syncErr, closeErr error
			if encodeErr == nil {
				syncErr = file.Sync()
			}
			closeErr = file.Close()
			if err := errors.Join(encodeErr, syncErr, closeErr); err != nil {
				return fmt.Errorf("backup: encode component %q: %w", comp.ID, err)
			}
			info, err := os.Stat(path)
			if err != nil {
				return fmt.Errorf("backup: stat spooled component %q: %w", comp.ID, err)
			}
			size = info.Size()
			sha = hex.EncodeToString(h.Sum(nil))
		case entry.Open != nil:
			if spoolDir == "" {
				dir, err := os.MkdirTemp("", "remilia-backup-spool-*")
				if err != nil {
					return fmt.Errorf("backup: create spool dir: %w", err)
				}
				spoolDir = dir
			}
			rc, err := entry.Open()
			if err != nil {
				return fmt.Errorf("backup: open component %q: %w", comp.ID, err)
			}
			file, err := os.CreateTemp(spoolDir, "component-*")
			if err != nil {
				_ = rc.Close()
				return fmt.Errorf("backup: spool component %q: %w", comp.ID, err)
			}
			path = file.Name()
			h := sha256.New()
			copied, copyErr := io.Copy(io.MultiWriter(file, h), rc)
			closeRCErr := rc.Close()
			syncErr := error(nil)
			if copyErr == nil {
				syncErr = file.Sync()
			}
			closeErr := file.Close()
			err = errors.Join(copyErr, closeRCErr, syncErr, closeErr)
			if err != nil {
				return fmt.Errorf("backup: spool component %q: %w", comp.ID, err)
			}
			size = copied
			sha = hex.EncodeToString(h.Sum(nil))
		default:
			data = append([]byte(nil), entry.Data...)
			sum := sha256.Sum256(data)
			size = int64(len(data))
			sha = hex.EncodeToString(sum[:])
		}
		comp.Size = size
		comp.SHA256 = sha
		man.Components = append(man.Components, comp)
		prepared = append(prepared, spooled{entry: entry, comp: comp, size: size, sha: sha, data: data, path: path})
	}
	if len(man.Accounts) == 0 {
		derived := make(map[string]struct{})
		for _, comp := range man.Components {
			if (comp.Kind == KindState || comp.Kind == KindRebuildable) && comp.Account != "" {
				derived[comp.Account] = struct{}{}
			}
		}
		man.Accounts = sortedKeys(derived)
	}
	man.ComputeEncryptionSummary()
	if err := man.Validate(); err != nil {
		return err
	}
	manifestRaw, err := jsonx.Marshal(man)
	if err != nil {
		return fmt.Errorf("backup: encode manifest: %w", err)
	}
	if _, err := io.WriteString(w, ArchiveMagic); err != nil {
		return err
	}
	sum := sha256.Sum256(manifestRaw)
	manifestHeader, err := jsonx.Marshal(frameHeader{
		Type:   "manifest",
		Length: int64(len(manifestRaw)),
		SHA256: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return err
	}
	if err := writeFrameHeader(w, manifestHeader); err != nil {
		return err
	}
	if _, err := w.Write(manifestRaw); err != nil {
		return err
	}
	rolling := sha256.New()
	rolling.Write(manifestRaw)
	for _, item := range prepared {
		header, err := jsonx.Marshal(frameHeader{
			Type:   "component",
			ID:     item.comp.ID,
			Length: item.size,
			SHA256: item.sha,
		})
		if err != nil {
			return err
		}
		if err := writeFrameHeader(w, header); err != nil {
			return err
		}
		mw := io.MultiWriter(w, rolling)
		if item.path != "" {
			file, err := os.Open(item.path)
			if err != nil {
				return fmt.Errorf("backup: reopen spooled component %q: %w", item.comp.ID, err)
			}
			_, copyErr := io.Copy(mw, file)
			closeErr := file.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return fmt.Errorf("backup: write component %q: %w", item.comp.ID, err)
			}
		} else {
			if _, err := mw.Write(item.data); err != nil {
				return fmt.Errorf("backup: write component %q: %w", item.comp.ID, err)
			}
		}
	}
	endRaw, err := jsonx.Marshal(endFrame{
		Type:       "end",
		Components: len(man.Components),
		SHA256:     hex.EncodeToString(rolling.Sum(nil)),
	})
	if err != nil {
		return err
	}
	return writeFrameHeader(w, endRaw)
}

func writeFrameHeader(w io.Writer, header []byte) error {
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write([]byte{'\n'})
	return err
}

// WriteFileAtomic 通过同目录临时文件 + fsync + rename 原子写出归档，
// 失败/取消不会留下半截目标文件。
func WriteFileAtomic(path string, manifest Manifest, entries []ArchiveEntry) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("backup: archive path is required")
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("backup: create archive dir: %w", err)
		}
	}
	file, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("backup: create temp archive: %w", err)
	}
	tmp := file.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := WriteArchive(file, manifest, entries); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("backup: sync archive: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("backup: close archive: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("backup: activate archive: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// InspectFile 只读取并校验归档 magic 与 manifest 帧，不要求加密密钥。
func InspectFile(path string) (Manifest, error) {
	file, err := os.Open(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: open archive: %w", err)
	}
	defer func() { _ = file.Close() }()
	return Inspect(file)
}

// Inspect 从 r 读取并校验归档 magic 与 manifest 帧。
func Inspect(r io.Reader) (Manifest, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	man, _, err := readManifestFrame(br)
	return man, err
}

func readMagic(br *bufio.Reader) error {
	buf := make([]byte, len(ArchiveMagic))
	if _, err := io.ReadFull(br, buf); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%w: archive header is incomplete", ErrTruncated)
		}
		return fmt.Errorf("backup: read archive header: %w", err)
	}
	if string(buf) != ArchiveMagic {
		return fmt.Errorf("%w: not a remilia backup archive (bad magic)", ErrCorrupt)
	}
	return nil
}

func readManifestFrame(br *bufio.Reader) (Manifest, []byte, error) {
	if err := readMagic(br); err != nil {
		return Manifest{}, nil, err
	}
	header, err := readHeader(br)
	if err != nil {
		return Manifest{}, nil, err
	}
	if header.Type != "manifest" {
		return Manifest{}, nil, fmt.Errorf("%w: first frame is %q, expected manifest", ErrCorrupt, header.Type)
	}
	if header.Length < 0 || header.Length > MaxManifestBytes {
		return Manifest{}, nil, fmt.Errorf("%w: manifest length %d exceeds limit %d", ErrCorrupt, header.Length, MaxManifestBytes)
	}
	if _, err := parseHexSHA256(header.SHA256); err != nil {
		return Manifest{}, nil, fmt.Errorf("%w: manifest frame sha256 is invalid", ErrCorrupt)
	}
	raw := make([]byte, int(header.Length))
	if _, err := io.ReadFull(br, raw); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return Manifest{}, nil, fmt.Errorf("%w: manifest payload is incomplete", ErrTruncated)
		}
		return Manifest{}, nil, fmt.Errorf("backup: read manifest: %w", err)
	}
	sum := sha256.Sum256(raw)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), header.SHA256) {
		return Manifest{}, nil, fmt.Errorf("%w: manifest frame checksum mismatch", ErrChecksumMismatch)
	}
	var man Manifest
	if err := jsonx.Unmarshal(raw, &man); err != nil {
		return Manifest{}, nil, fmt.Errorf("%w: decode manifest: %v", ErrCorrupt, err)
	}
	if err := man.Validate(); err != nil {
		return Manifest{}, nil, err
	}
	return man, raw, nil
}

func readHeader(br *bufio.Reader) (frameHeader, error) {
	var header frameHeader
	line, atEOF, err := readBoundedLine(br, maxHeaderLine)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return header, fmt.Errorf("%w: archive ended before frame header", ErrTruncated)
		}
		if errors.Is(err, ErrRecordTooLarge) {
			return header, fmt.Errorf("%w: frame header exceeds %d bytes", ErrCorrupt, maxHeaderLine)
		}
		return header, fmt.Errorf("%w: read frame header: %v", ErrCorrupt, err)
	}
	if atEOF {
		return header, fmt.Errorf("%w: frame header is incomplete", ErrTruncated)
	}
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return header, fmt.Errorf("%w: empty frame header", ErrCorrupt)
	}
	if err := jsonx.Unmarshal(line, &header); err != nil {
		return header, fmt.Errorf("%w: decode frame header: %v", ErrCorrupt, err)
	}
	return header, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type archiveSink struct {
	onState func(Component, StateRecord) error
	onMedia func(Component, MediaFile) error
}

func walkArchive(r io.Reader, opts VerifyOptions, sink archiveSink) (VerifyReport, error) {
	if r == nil {
		return VerifyReport{}, errors.New("backup: reader is required")
	}
	br := bufio.NewReaderSize(r, 64<<10)
	man, manifestRaw, err := readManifestFrame(br)
	if err != nil {
		return VerifyReport{}, err
	}
	// #766：较新 framework 创建的归档 fail closed，避免旧二进制静默接受
	// 未知 namespace/记录语义；缺省 current 版本时不检查。
	if err := CheckToolCompatibility(man, opts.CurrentFrameworkVersion); err != nil {
		return VerifyReport{}, err
	}
	report := VerifyReport{
		Manifest:   CloneManifest(man),
		Components: make([]ComponentReport, 0, len(man.Components)),
		Encrypted:  man.Encryption.Enabled,
	}
	rolling := sha256.New()
	rolling.Write(manifestRaw)
	seenRecords := make(map[string]struct{})
	remainingIDs := make(map[string]struct{}, len(man.Components))
	for _, comp := range man.Components {
		remainingIDs[comp.ID] = struct{}{}
	}
	for _, comp := range man.Components {
		header, err := readHeader(br)
		if err != nil {
			if errors.Is(err, ErrTruncated) {
				return VerifyReport{}, fmt.Errorf("%w: component %q frame missing", err, comp.ID)
			}
			return VerifyReport{}, err
		}
		switch header.Type {
		case "component":
		case "end":
			return VerifyReport{}, fmt.Errorf("%w: component %q is missing before end frame", ErrMissingComponent, comp.ID)
		default:
			return VerifyReport{}, fmt.Errorf("%w: unexpected frame type %q", ErrCorrupt, header.Type)
		}
		if header.ID != comp.ID {
			if _, inManifest := remainingIDs[header.ID]; inManifest {
				return VerifyReport{}, fmt.Errorf("%w: expected component %q but found %q", ErrMissingComponent, comp.ID, header.ID)
			}
			return VerifyReport{}, fmt.Errorf("%w: frame references unknown component %q", ErrUnexpectedComponent, header.ID)
		}
		delete(remainingIDs, comp.ID)
		if comp.Encryption != nil && opts.Keyring == nil {
			return VerifyReport{}, fmt.Errorf("%w: component %s is encrypted but no key material/keyring is configured", envelope.ErrNoKey, comp.ID)
		}
		if comp.Encryption == nil && opts.RejectPlaintext {
			return VerifyReport{}, fmt.Errorf("%w: component %s is plaintext and plaintext archives are rejected by policy", envelope.ErrPlaintext, comp.ID)
		}
		if header.Length != comp.Size || !strings.EqualFold(header.SHA256, comp.SHA256) {
			return VerifyReport{}, fmt.Errorf("%w: component %q frame metadata does not match manifest", ErrCorrupt, comp.ID)
		}
		if _, err := parseHexSHA256(header.SHA256); err != nil {
			return VerifyReport{}, fmt.Errorf("%w: component %q frame sha256 is invalid", ErrCorrupt, comp.ID)
		}
		cr := &countingReader{r: br}
		lr := &io.LimitedReader{R: cr, N: comp.Size}
		frameHash := sha256.New()
		tee := io.TeeReader(lr, io.MultiWriter(frameHash, rolling))
		payloadBR := bufio.NewReaderSize(tee, 64<<10)
		wrappedSink := payloadSink{
			onState: func(c Component, rec StateRecord) error {
				if sink.onState != nil {
					if err := sink.onState(c, rec); err != nil {
						return err
					}
				}
				id := c.Account + "\x00" + rec.Namespace + "\x00" + rec.Key
				if _, dup := seenRecords[id]; dup {
					return fmt.Errorf("%w: duplicate record %s/%s for account %s across components", ErrCorrupt, rec.Namespace, rec.Key, c.Account)
				}
				seenRecords[id] = struct{}{}
				return nil
			},
			onMedia: func(c Component, file MediaFile) error {
				if sink.onMedia != nil {
					return sink.onMedia(c, file)
				}
				return nil
			},
		}
		count, err := decodePayload(payloadBR, comp, opts, wrappedSink)
		if err != nil {
			return VerifyReport{}, err
		}
		if cr.n != comp.Size {
			return VerifyReport{}, fmt.Errorf("%w: component %q payload is shorter than declared (%d < %d)", ErrTruncated, comp.ID, cr.n, comp.Size)
		}
		if !strings.EqualFold(hex.EncodeToString(frameHash.Sum(nil)), comp.SHA256) {
			return VerifyReport{}, fmt.Errorf("%w: component %q payload checksum mismatch", ErrChecksumMismatch, comp.ID)
		}
		if count != comp.Records {
			return VerifyReport{}, fmt.Errorf("%w: %w: component %q count=%d want=%d", ErrRecordCountMismatch, ErrCorrupt, comp.ID, count, comp.Records)
		}
		report.Components = append(report.Components, ComponentReport{
			Component: CloneManifest(Manifest{Components: []Component{comp}}).Components[0],
			Records:   count,
			Encrypted: comp.Encryption != nil,
		})
	}
	if err := readAndVerifyEndFrame(br, rolling, len(man.Components)); err != nil {
		return VerifyReport{}, err
	}
	return report, nil
}

func readAndVerifyEndFrame(br *bufio.Reader, rolling hash.Hash, expectedComponents int) error {
	line, atEOF, err := readBoundedLine(br, maxHeaderLine)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: archive ended before end frame", ErrTruncated)
		}
		return fmt.Errorf("%w: read end frame: %v", ErrCorrupt, err)
	}
	if atEOF {
		return fmt.Errorf("%w: end frame is incomplete", ErrTruncated)
	}
	line = bytes.TrimSpace(line)
	var ef endFrame
	if err := jsonx.Unmarshal(line, &ef); err != nil {
		return fmt.Errorf("%w: decode end frame: %v", ErrCorrupt, err)
	}
	if ef.Type != "end" {
		if ef.Type == "component" {
			return fmt.Errorf("%w: unexpected extra component frame", ErrUnexpectedComponent)
		}
		return fmt.Errorf("%w: expected end frame, got %q", ErrCorrupt, ef.Type)
	}
	if ef.Components != expectedComponents {
		return fmt.Errorf("%w: end frame reports %d components, manifest has %d", ErrMissingComponent, ef.Components, expectedComponents)
	}
	want := hex.EncodeToString(rolling.Sum(nil))
	if !strings.EqualFold(ef.SHA256, want) {
		return fmt.Errorf("%w: archive rolling checksum mismatch", ErrChecksumMismatch)
	}
	var extra [1]byte
	n, readErr := br.Read(extra[:])
	if n > 0 {
		return fmt.Errorf("%w: trailing bytes after end frame", ErrCorrupt)
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return fmt.Errorf("%w: read trailing data: %v", ErrCorrupt, readErr)
	}
	return nil
}

// VerifyReader 流式校验归档的完整性、manifest 兼容性、组件/记录数、校验和与
// 加密可解密性，但不保留记录内容。加密组件需要 opts.Keyring。
func VerifyReader(r io.Reader, opts VerifyOptions) (VerifyReport, error) {
	return walkArchive(r, opts, archiveSink{})
}

// VerifyFile 校验磁盘上的归档文件。
func VerifyFile(path string, opts VerifyOptions) (VerifyReport, error) {
	file, err := os.Open(path)
	if err != nil {
		return VerifyReport{}, fmt.Errorf("backup: open archive: %w", err)
	}
	defer func() { _ = file.Close() }()
	return VerifyReader(file, opts)
}

// DecodeReader 流式校验并解码归档，返回全部状态/媒体记录。
func DecodeReader(r io.Reader, opts VerifyOptions) (*Archive, error) {
	archive := &Archive{}
	collect := archiveSink{
		onState: func(comp Component, rec StateRecord) error {
			dc := findOrCreateDecoded(archive, comp)
			dc.StateRecords = append(dc.StateRecords, rec.Clone())
			return nil
		},
		onMedia: func(comp Component, file MediaFile) error {
			dc := findOrCreateDecoded(archive, comp)
			dc.MediaFiles = append(dc.MediaFiles, file.Clone())
			return nil
		},
	}
	report, err := walkArchive(r, opts, collect)
	if err != nil {
		return nil, err
	}
	archive.Manifest = report.Manifest
	return archive, nil
}

func findOrCreateDecoded(archive *Archive, comp Component) *DecodedComponent {
	for i := range archive.Components {
		if archive.Components[i].Component.ID == comp.ID {
			return &archive.Components[i]
		}
	}
	archive.Components = append(archive.Components, DecodedComponent{Component: comp})
	return &archive.Components[len(archive.Components)-1]
}

// DecodeFile 校验并解码磁盘上的归档文件。
func DecodeFile(path string, opts VerifyOptions) (*Archive, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("backup: open archive: %w", err)
	}
	defer func() { _ = file.Close() }()
	return DecodeReader(file, opts)
}
