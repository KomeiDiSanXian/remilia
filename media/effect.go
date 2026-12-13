package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
)

// prepareReadLimit 是没有配置 max_bytes 时单次读取本地媒体的上限。
const prepareReadLimit = 512 << 20

// PrepareEffect 为出站效果补齐媒体引用（#238）。
//
// 对每个媒体段：
//   - 已有 MediaHash 时保持不变；
//   - URL 已在缓存中时从 LookupURL 补 hash；
//   - Extra["file_path"] 存在时读取文件写入 Store，并补 MediaHash/MIME/Size。
//
// 返回的 effect 只包含 hash/URL/本地路径引用，不包含媒体字节；调用方即使
// 收到错误也应按原样继续发送（缓存是辅助能力）。
func PrepareEffect(ctx context.Context, store Store, e effect.Effect) (effect.Effect, error) {
	if store == nil || len(e.Message.Segments) == 0 {
		return e, nil
	}
	segments := make([]event.Segment, len(e.Message.Segments))
	copy(segments, e.Message.Segments)
	var errs []error
	firstHash := ""
	for i := range segments {
		segment := &segments[i]
		if !isMediaSegment(segment.Type) {
			continue
		}
		hash := segment.MediaHash
		if hash == "" && segment.URL != "" {
			if finder, ok := store.(interface {
				LookupURL(context.Context, string) (Ref, bool)
			}); ok {
				if ref, found := finder.LookupURL(ctx, segment.URL); found {
					hash = ref.Hash
					if segment.MIME == "" {
						segment.MIME = ref.MIME
					}
					if segment.Size == 0 {
						segment.Size = ref.Size
					}
				}
			}
		}
		if hash == "" {
			filePath := event.SegmentFilePath(*segment)
			if filePath == "" {
				continue
			}
			ref, err := putLocalFile(ctx, store, filePath, segment.MIME, segment.Name)
			if err != nil {
				errs = append(errs, fmt.Errorf("media: cache %s: %w", filePath, err))
				continue
			}
			hash = ref.Hash
			if segment.MIME == "" {
				segment.MIME = ref.MIME
			}
			if segment.Size == 0 {
				segment.Size = ref.Size
			}
			if segment.Name == "" {
				segment.Name = ref.Name
			}
		}
		if normalized, err := NormalizeHash(hash); err == nil {
			segment.MediaHash = normalized
			if firstHash == "" {
				firstHash = normalized
			}
		}
	}
	e.Message.Segments = segments
	if e.Message.MediaHash == "" {
		e.Message.MediaHash = firstHash
	}
	return e, errors.Join(errs...)
}

// putLocalFile 读取本地文件并写入缓存；超大文件按 ErrTooLarge 返回。
func putLocalFile(ctx context.Context, store Store, filePath, segmentMIME, segmentName string) (Ref, error) {
	limit := store.Stats().MaxBytes
	if limit <= 0 {
		limit = prepareReadLimit
	}
	f, err := os.Open(filePath)
	if err != nil {
		return Ref{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return Ref{}, err
	}
	if int64(len(data)) > limit {
		return Ref{}, ErrTooLarge
	}
	mimeType := segmentMIME
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	name := segmentName
	if name == "" {
		name = filepath.Base(filePath)
	}
	return store.Put(ctx, data, Meta{MIME: mimeType, Name: name})
}

func isMediaSegment(kind event.SegmentType) bool {
	switch kind {
	case event.SegmentImage, event.SegmentAudio, event.SegmentVideo, event.SegmentFile:
		return true
	default:
		return false
	}
}
