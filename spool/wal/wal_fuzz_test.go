package wal

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func fuzzWALFrame(payload []byte) []byte {
	frame := make([]byte, headerSize+len(payload))
	binary.BigEndian.PutUint32(frame[0:4], magic)
	binary.BigEndian.PutUint16(frame[4:6], version)
	binary.BigEndian.PutUint32(frame[8:12], uint32(len(payload)))
	binary.BigEndian.PutUint32(frame[12:16], crc32.Checksum(payload, castagnoli))
	copy(frame[headerSize:], payload)
	return frame
}

func FuzzWALFrameInspectAndOpen(f *testing.F) {
	deliveryJSON, err := jsonx.Marshal(transport.Delivery{
		Receipt: "receipt-1",
		Seq:     1,
		Pos:     "1",
		Raw: transport.RawEvent{
			Payload: []byte(`{"post_type":"message"}`),
		},
	})
	if err != nil {
		f.Fatalf("marshal delivery: %v", err)
	}
	validLog := fuzzWALFrame(deliveryJSON)
	badCRC := append([]byte(nil), validLog...)
	badCRC[len(badCRC)-1] ^= 0xff
	badVersion := append([]byte(nil), validLog...)
	binary.BigEndian.PutUint16(badVersion[4:6], version+1)
	badLength := make([]byte, headerSize)
	binary.BigEndian.PutUint32(badLength[0:4], magic)
	binary.BigEndian.PutUint16(badLength[4:6], version)
	binary.BigEndian.PutUint32(badLength[8:12], 0)
	seeds := [][2][]byte{
		{nil, nil},
		{validLog, nil},
		{validLog, []byte(`{"seq":1}`)},
		{validLog, []byte(`{"seq":1,"next":1,"done":null,"committed":1}`)},
		{validLog[:len(validLog)-3], nil},
		{validLog[:8], nil},
		{[]byte("R2L"), nil},
		{[]byte("bad-magic-bytes"), nil},
		{badVersion, nil},
		{badLength, nil},
		{badCRC, nil},
		{fuzzWALFrame([]byte(`not json`)), nil},
		{fuzzWALFrame(nil), nil},
		{validLog, []byte(`{`)},
		{validLog, []byte(`null`)},
		{nil, []byte(`{"seq":5,"next":1}`)},
		{append(append([]byte(nil), validLog...), []byte("trailing")...), nil},
		{append(append([]byte(nil), deliveryJSON...), []byte("trailing")...), nil},
	}
	for _, seed := range seeds {
		f.Add(seed[0], seed[1])
	}
	writeWAL := func(t *testing.T, dir string, logData, commitData []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "wal.log"), logData, 0o600); err != nil {
			t.Fatalf("write wal.log: %v", err)
		}
		if len(commitData) > 0 {
			if err := os.WriteFile(filepath.Join(dir, "commit.json"), commitData, 0o600); err != nil {
				t.Fatalf("write commit.json: %v", err)
			}
		}
	}
	f.Fuzz(func(t *testing.T, logData, commitData []byte) {
		if len(logData) > 64<<10 || len(commitData) > 64<<10 {
			return
		}
		inspectDir := t.TempDir()
		writeWAL(t, inspectDir, logData, commitData)
		info1, err1 := Inspect(inspectDir)
		info2, err2 := Inspect(inspectDir)
		if (err1 == nil) != (err2 == nil) || info1 != info2 {
			t.Fatalf("Inspect not deterministic: %+v/%v vs %+v/%v", info1, err1, info2, err2)
		}
		if err1 == nil {
			if info1.Bytes != int64(len(logData)) {
				t.Fatalf("Inspect Bytes = %d, want %d", info1.Bytes, len(logData))
			}
			if info1.Records != info1.Committed+info1.Pending {
				t.Fatalf("Inspect counters inconsistent: %+v", info1)
			}
			if info1.Committed > info1.Records {
				t.Fatalf("Inspect Committed > Records: %+v", info1)
			}
		}

		openDir := t.TempDir()
		writeWAL(t, openDir, logData, commitData)
		w, err := OpenConfig(Config{Dir: openDir, HistoryDir: "-"})
		if err != nil {
			if w != nil {
				t.Fatalf("OpenConfig returned WAL on error %v: %+v", err, w)
			}
			return
		}
		if w == nil {
			t.Fatal("OpenConfig returned nil WAL without error")
		}
		if err := w.Close(); err != nil {
			t.Fatalf("WAL.Close: %v", err)
		}
		// Reopening the (possibly truncated/compacted) log must succeed.
		w2, err := OpenConfig(Config{Dir: openDir, HistoryDir: "-"})
		if err != nil {
			t.Fatalf("second OpenConfig failed after load/close: %v", err)
		}
		if err := w2.Close(); err != nil {
			t.Fatalf("second WAL.Close: %v", err)
		}
	})
}
