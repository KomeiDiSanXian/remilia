package fileoutbox

import (
	"context"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func fuzzOutboxFrame(typ uint16, payload []byte) []byte {
	frame := make([]byte, headerSize+len(payload))
	binary.BigEndian.PutUint32(frame[0:4], magic)
	binary.BigEndian.PutUint16(frame[4:6], version)
	binary.BigEndian.PutUint16(frame[6:8], typ)
	binary.BigEndian.PutUint32(frame[8:12], uint32(len(payload)))
	binary.BigEndian.PutUint32(frame[12:16], crc32.Checksum(payload, castagnoli))
	copy(frame[headerSize:], payload)
	return frame
}

func fuzzOutboxEffectFrame(seq uint64, e effect.Effect) ([]byte, error) {
	raw, err := jsonx.Marshal(e)
	if err != nil {
		return nil, err
	}
	payload := make([]byte, 8+len(raw))
	binary.BigEndian.PutUint64(payload[:8], seq)
	copy(payload[8:], raw)
	return fuzzOutboxFrame(frameEffect, payload), nil
}

func FuzzOutboxLogFrameLoading(f *testing.F) {
	effectSeed := effect.Effect{
		ID:       "e1",
		DedupKey: "d1",
		ShardKey: "s1",
		Action:   effect.ActionSend,
		Chat:     event.Chat{ID: "c1"},
		Message:  effect.Message{Segments: []event.Segment{{Type: event.SegmentText, Text: "hi"}}},
	}
	effectFrame, err := fuzzOutboxEffectFrame(1, effectSeed)
	if err != nil {
		f.Fatalf("build effect frame: %v", err)
	}
	commitPayloadBytes := make([]byte, commitPayload)
	binary.BigEndian.PutUint64(commitPayloadBytes[:8], 1)
	binary.BigEndian.PutUint64(commitPayloadBytes[8:], uint64(time.Date(2100, 1, 2, 3, 4, 5, 0, time.UTC).UnixMilli()))
	commitFrame := fuzzOutboxFrame(frameCommit, commitPayloadBytes)
	// #679：预发布 8 字节 commit 帧（legacyCommitPayload）已移除；保留为损坏帧 fuzz seed。
	shortCommitFrame := fuzzOutboxFrame(frameCommit, commitPayloadBytes[:8])
	combined := append(append([]byte(nil), effectFrame...), commitFrame...)

	for _, seed := range [][]byte{
		nil,
		[]byte("x"),
		fuzzOutboxFrame(frameEffect, []byte("short")),
		effectFrame,
		combined,
		fuzzOutboxFrame(frameEffect, append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, []byte(`not json`)...)),
		shortCommitFrame,
		commitFrame,
		fuzzOutboxFrame(99, []byte("bad type")),
		append(append([]byte(nil), effectFrame...), []byte("garbage")...),
		append(append([]byte(nil), effectFrame[:len(effectFrame)-4]...), 0, 0, 0, 0),
		append(append([]byte(nil), effectFrame...), effectFrame...),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		dir := t.TempDir()
		logPath := filepath.Join(dir, "outbox.log")
		if err := os.WriteFile(logPath, data, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		cfg := Config{
			Dir:           dir,
			DoneRetention: time.Hour,
			Send: func(context.Context, effect.Effect) error {
				return nil
			},
		}
		out, err := Open(context.Background(), cfg)
		if err != nil {
			if out != nil {
				t.Fatalf("Open returned outbox on error %v", err)
			}
			return
		}
		if out == nil {
			t.Fatal("Open returned nil outbox without error")
		}
		if err := out.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// The loaded log may have been rewritten/compacted; reopening must work.
		out2, err := Open(context.Background(), cfg)
		if err != nil {
			t.Fatalf("second Open after rewrite failed: %v", err)
		}
		if err := out2.Close(context.Background()); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	})
}
