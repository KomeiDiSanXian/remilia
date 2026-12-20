package backup

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"
)

func seedArchiveBytes() []byte {
	ctx := context.Background()
	comp := Component{
		ID: testAccount + "/fsm", Name: "fsm", Kind: KindState, Account: testAccount,
		Format: StatePayloadFormat, Records: 1,
	}
	man := testManifest([]string{testAccount}, comp)
	var buf bytes.Buffer
	_ = WriteArchive(&buf, man, []ArchiveEntry{{
		Component: comp,
		Encode: func(w io.Writer) error {
			return EncodeStateRecords(ctx, w, AccountScope(testAccount), nil, []StateRecord{
				{Namespace: testAccount + "/fsm", Key: "k", Value: []byte(`{"schema_version":1,"value":"v"}`), ExpiresAt: new(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))},
			})
		},
	}})
	return buf.Bytes()
}

func FuzzInspectArchive(f *testing.F) {
	f.Add(seedArchiveBytes())
	f.Add([]byte(ArchiveMagic))
	f.Add([]byte("not-an-archive"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = Inspect(bytes.NewReader(data))
	})
}

func FuzzDecodeArchive(f *testing.F) {
	f.Add(seedArchiveBytes())
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		opts := VerifyOptions{MaxLineBytes: 1 << 16}
		_, _ = DecodeReader(bytes.NewReader(data), opts)
	})
}
