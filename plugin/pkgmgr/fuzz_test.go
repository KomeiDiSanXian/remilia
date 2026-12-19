package pkgmgr

import (
	"encoding/base64"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func encodeIndexBytes(idx *Index) ([]byte, error) { return jsonx.Marshal(idx) }

func FuzzParseRegistryIndex(f *testing.F) {
	sig := base64.StdEncoding.EncodeToString(make([]byte, 64))
	hash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	valid := `{"schema":1,"packages":[{"name":"demo","versions":[{"version":"1.0.0","manifest":"m.json","artifact":"a.wasm","manifest_sha256":"` + hash + `","artifact_sha256":"` + hash + `","key_id":"k","signature":"` + sig + `"}]}]}`
	f.Add([]byte(valid))
	f.Add([]byte(`{"schema":2,"packages":[]}`))
	f.Add([]byte(`{"schema":1,"packages":[{"name":"a","versions":[]}]}`))
	f.Add([]byte(`{"schema":1,"packages":[]}`))
	f.Add([]byte(`not json`))
	f.Add([]byte(``))
	f.Fuzz(func(t *testing.T, data []byte) {
		idx, err := ParseIndex(data)
		if err != nil {
			return
		}
		if idx == nil || idx.Schema != IndexSchema {
			t.Fatalf("ParseIndex returned invalid index %+v", idx)
		}
		// 校验通过后重新编码必须仍可解析（确定性 schema）。
		encoded, err := encodeIndexBytes(idx)
		if err != nil {
			t.Fatalf("rebuild index: %v", err)
		}
		if _, err := ParseIndex(encoded); err != nil {
			t.Fatalf("re-parsed validated index failed: %v", err)
		}
	})
}
