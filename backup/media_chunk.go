package backup

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"sort"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
)

const (
	// mediaChunkBytes 是单条媒体块记录的原始数据上限（1 MiB）。
	//
	// 单条记录经 base64/信封封装后仍远低于 DefaultMaxLineBytes，保证大文件
	// 备份不会触发 ErrRecordTooLarge，同时编码/校验内存按块有界（#922）。
	mediaChunkBytes = 1 << 20

	mediaSchemaLegacyPlain  = 0
	mediaSchemaLegacySealed = 1
	mediaSchemaChunkPlain   = 2
	mediaSchemaChunkSealed  = 3

	mediaChunkFrameMaxMeta = 64 << 10
)

type mediaChunkMeta struct {
	Path        string `json:"path"`
	Mode        uint32 `json:"mode,omitempty"`
	Index       int    `json:"index"`
	Final       bool   `json:"final,omitempty"`
	Size        int64  `json:"size,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	ChunkSHA256 string `json:"chunk_sha256"`
}

type mediaChunkLine struct {
	Schema      int    `json:"schema"`
	Path        string `json:"path"`
	Mode        uint32 `json:"mode,omitempty"`
	Index       int    `json:"index"`
	Final       bool   `json:"final,omitempty"`
	Size        int64  `json:"size,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	ChunkSHA256 string `json:"chunk_sha256"`
	Data        []byte `json:"data"`
}

func normalizeMediaMode(mode uint32) uint32 {
	mode &= 0o777
	if mode == 0 {
		return 0o600
	}
	return mode
}

// encodeMediaChunkFrame 把块元数据与原始数据封装进同一个明文帧，供信封加密。
//
// 帧格式：[4 字节大端元数据长度][JSON 元数据][原始数据]。原始数据不再做
// 内层 base64，避免旧 sealedLine 对媒体数据产生双重 base64 膨胀（#922）。
func encodeMediaChunkFrame(meta mediaChunkMeta, data []byte) ([]byte, error) {
	metaRaw, err := jsonx.Marshal(meta)
	if err != nil {
		return nil, err
	}
	if len(metaRaw) == 0 || len(metaRaw) > mediaChunkFrameMaxMeta {
		return nil, fmt.Errorf("backup: media chunk metadata size %d exceeds limit", len(metaRaw))
	}
	frame := make([]byte, 4+len(metaRaw)+len(data))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(metaRaw)))
	copy(frame[4:], metaRaw)
	copy(frame[4+len(metaRaw):], data)
	return frame, nil
}

func decodeMediaChunkFrame(frame []byte) (mediaChunkMeta, []byte, error) {
	var meta mediaChunkMeta
	if len(frame) < 4 {
		return meta, nil, errors.New("media chunk frame is too short")
	}
	metaLen := int(binary.BigEndian.Uint32(frame[:4]))
	if metaLen <= 0 || metaLen > mediaChunkFrameMaxMeta || 4+metaLen > len(frame) {
		return meta, nil, fmt.Errorf("invalid media chunk metadata length %d", metaLen)
	}
	if err := jsonx.Unmarshal(frame[4:4+metaLen], &meta); err != nil {
		return meta, nil, fmt.Errorf("decode media chunk metadata: %w", err)
	}
	return meta, frame[4+metaLen:], nil
}

func readMediaChunk(br *bufio.Reader, buf []byte) (int, bool, error) {
	n, err := io.ReadFull(br, buf)
	switch {
	case err == nil:
		if _, peekErr := br.Peek(1); peekErr != nil {
			if errors.Is(peekErr, io.EOF) {
				return n, true, nil
			}
			return n, false, peekErr
		}
		return n, false, nil
	case errors.Is(err, io.EOF):
		return 0, true, nil
	case errors.Is(err, io.ErrUnexpectedEOF):
		return n, true, nil
	default:
		return n, false, err
	}
}

func encodeMediaStream(ctx context.Context, w io.Writer, scope string, keyring *envelope.Keyring, path string, mode uint32, r io.Reader, workspace []byte) error {
	if err := ValidateRelativePath(path); err != nil {
		return err
	}
	mode = normalizeMediaMode(mode)
	br := bufio.NewReaderSize(r, 64<<10)
	chunk := workspace
	if len(chunk) != mediaChunkBytes {
		chunk = make([]byte, mediaChunkBytes)
	}
	wholeHash := sha256.New()
	var total int64
	for index := 0; ; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, final, err := readMediaChunk(br, chunk)
		if err != nil {
			return err
		}
		data := chunk[:n]
		chunkSum := sha256.Sum256(data)
		_, _ = wholeHash.Write(data)
		total += int64(n)
		meta := mediaChunkMeta{
			Path:        path,
			Mode:        mode,
			Index:       index,
			Final:       final,
			ChunkSHA256: hex.EncodeToString(chunkSum[:]),
		}
		if final {
			meta.Size = total
			meta.SHA256 = hex.EncodeToString(wholeHash.Sum(nil))
		}
		if keyring == nil {
			line := mediaChunkLine{
				Schema:      mediaSchemaChunkPlain,
				Path:        meta.Path,
				Mode:        meta.Mode,
				Index:       meta.Index,
				Final:       meta.Final,
				Size:        meta.Size,
				SHA256:      meta.SHA256,
				ChunkSHA256: meta.ChunkSHA256,
				Data:        data,
			}
			raw, err := jsonx.Marshal(line)
			if err != nil {
				return err
			}
			if err := writeFullLine(w, raw); err != nil {
				return err
			}
		} else {
			frame, err := encodeMediaChunkFrame(meta, data)
			if err != nil {
				return err
			}
			sealed, err := keyring.Seal(scope, frame)
			if err != nil {
				return err
			}
			raw, err := jsonx.Marshal(sealedLine{
				Schema: mediaSchemaChunkSealed,
				Sealed: base64.StdEncoding.EncodeToString(sealed),
			})
			if err != nil {
				return err
			}
			if err := writeFullLine(w, raw); err != nil {
				return err
			}
		}
		if final {
			return nil
		}
	}
}

type mediaAssembly struct {
	mode    uint32
	next    int
	hash    hash.Hash
	size    int64
	collect bool
	data    []byte
}

type mediaAssembler struct {
	files map[string]*mediaAssembly
}

func newMediaAssembler() *mediaAssembler {
	return &mediaAssembler{files: make(map[string]*mediaAssembly)}
}

func (m *mediaAssembler) hasInProgress(path string) bool {
	_, ok := m.files[path]
	return ok
}

func (m *mediaAssembler) acceptChunk(comp Component, lineNo int, meta mediaChunkMeta, data []byte, seen map[string]struct{}, sink payloadSink) (bool, error) {
	if err := ValidateRelativePath(meta.Path); err != nil {
		return false, fmt.Errorf("%w: component %s line %d: %v", ErrUnsafePath, comp.ID, lineNo, err)
	}
	if _, dup := seen[meta.Path]; dup {
		return false, fmt.Errorf("%w: component %s line %d: duplicate media path %q", ErrCorrupt, comp.ID, lineNo, meta.Path)
	}
	mode := normalizeMediaMode(meta.Mode)
	asm := m.files[meta.Path]
	if asm == nil {
		if meta.Index != 0 {
			return false, fmt.Errorf("%w: component %s line %d: media %q chunk sequence starts at %d, want 0", ErrCorrupt, comp.ID, lineNo, meta.Path, meta.Index)
		}
		asm = &mediaAssembly{
			mode:    mode,
			hash:    sha256.New(),
			collect: sink.onMedia != nil,
		}
		m.files[meta.Path] = asm
	} else {
		if meta.Index != asm.next {
			return false, fmt.Errorf("%w: component %s line %d: media %q chunk index %d, want %d", ErrCorrupt, comp.ID, lineNo, meta.Path, meta.Index, asm.next)
		}
		if mode != asm.mode {
			return false, fmt.Errorf("%w: component %s line %d: media %q mode changed mid-file", ErrCorrupt, comp.ID, lineNo, meta.Path)
		}
	}
	if _, err := parseHexSHA256(meta.ChunkSHA256); err != nil {
		return false, fmt.Errorf("%w: component %s line %d: media %q chunk sha256 is invalid", ErrCorrupt, comp.ID, lineNo, meta.Path)
	}
	chunkSum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(chunkSum[:]), meta.ChunkSHA256) {
		return false, fmt.Errorf("%w: component %s line %d: media %q chunk checksum mismatch", ErrChecksumMismatch, comp.ID, lineNo, meta.Path)
	}
	if !meta.Final && len(data) == 0 {
		return false, fmt.Errorf("%w: component %s line %d: media %q has empty non-final chunk", ErrCorrupt, comp.ID, lineNo, meta.Path)
	}
	_, _ = asm.hash.Write(data)
	asm.size += int64(len(data))
	if asm.collect {
		if asm.next == 0 && len(asm.data) == 0 && len(data) > 0 {
			asm.data = data
		} else if len(data) > 0 {
			asm.data = append(asm.data, data...)
		}
	}
	asm.next++
	if !meta.Final {
		return false, nil
	}
	if meta.Size < 0 || asm.size != meta.Size {
		return false, fmt.Errorf("%w: component %s line %d: media %q size=%d, want %d", ErrCorrupt, comp.ID, lineNo, meta.Path, asm.size, meta.Size)
	}
	if _, err := parseHexSHA256(meta.SHA256); err != nil {
		return false, fmt.Errorf("%w: component %s line %d: media %q sha256 is invalid", ErrCorrupt, comp.ID, lineNo, meta.Path)
	}
	if !strings.EqualFold(hex.EncodeToString(asm.hash.Sum(nil)), meta.SHA256) {
		return false, fmt.Errorf("%w: component %s line %d: media %q checksum mismatch", ErrChecksumMismatch, comp.ID, lineNo, meta.Path)
	}
	delete(m.files, meta.Path)
	seen[meta.Path] = struct{}{}
	if sink.onMedia != nil {
		fileData := asm.data
		if fileData == nil {
			fileData = []byte{}
		}
		if err := sink.onMedia(comp, MediaFile{Path: meta.Path, Data: fileData, Mode: asm.mode}); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (m *mediaAssembler) ensureComplete(comp Component) error {
	if len(m.files) == 0 {
		return nil
	}
	paths := make([]string, 0, len(m.files))
	for path := range m.files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return fmt.Errorf("%w: component %s media file %q is missing final chunk", ErrTruncated, comp.ID, paths[0])
}
