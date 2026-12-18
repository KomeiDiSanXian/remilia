package wechat

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func FuzzWechatDecodeWire(f *testing.F) {
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "wechat", Account: "bot"},
		BotID:   "bot-id",
		Secret:  "fuzz-secret",
	})
	if err != nil {
		f.Fatalf("New: %v", err)
	}
	for _, seed := range [][]byte{
		[]byte(`{"msgid":"m1","aibotid":"bot-id","create_time":1700000000,"chatid":"c1","chattype":"group","from":{"userid":"u1","corpid":"corp"},"msgtype":"text","text":{"content":"/help"}}`),
		[]byte(`{"msgid":"m2","create_time":1700000000,"chatid":"c2","chattype":"single","from":{"userid":"u2"},"msgtype":"image","image":{"url":"https://e/a.png","aeskey":"k"}}`),
		[]byte(`{"msgid":"m3","create_time":0,"from":{"userid":"u3"},"msgtype":"mixed","mixed":{"msg_item":[{"msgtype":"text","text":{"content":"a"}},{"msgtype":"image","image":{"url":"https://e/b.png","aeskey":"k2"}}]},"quote":{"msgtype":"text","text":{"content":"q"},"image":{"url":"https://e/q.png","aeskey":"qk"}}}`),
		[]byte(`{"msgid":"m4","create_time":1700000000,"chatid":"c1","chattype":"group","msgtype":"event","event":{"event_type":"template_card_event","event_key":"btn-1"}}`),
		[]byte(`{"msgid":"m5","create_time":1700000000,"chatid":"c1","chattype":"group","msgtype":"file","file":{"url":"https://e/f","aeskey":"k","name":"a.txt","size":12}}`),
		[]byte(`{"msgid":"m6","create_time":1700000000,"chatid":"c1","msgtype":"voice","voice":{"content":"spoken","aeskey":"k"}}`),
		[]byte(`{"msgid":"m7","msgtype":"video","video":{"url":"https://e/v.mp4","title":"T","size":30}}`),
		[]byte(`{"msgid":"","msgtype":"text","text":{"content":""}}`),
		[]byte(`{"msgid":"m8","msgtype":"text","text":null}`),
		[]byte(`{}`),
		[]byte(`null`),
		[]byte(`{`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		ev, err := a.Decode(transport.Delivery{
			Receipt: "fuzz-receipt",
			Raw:     transport.RawEvent{Payload: data},
		})
		if err != nil {
			return
		}
		if ev.Schema != event.SchemaVersion || ev.Platform != "wechat" ||
			ev.DedupKey != "fuzz-receipt" || ev.ID == "" || ev.Kind == "" ||
			ev.OccurredAt.IsZero() || ev.ReceivedAt.IsZero() {
			t.Fatalf("Decode accepted payload but produced malformed event: %+v\npayload=%s", ev, data)
		}
	})
}

func FuzzWechatFrameJSON(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"cmd":"aibot_msg_callback","headers":{"req_id":"r1","chat_id":"c1","msg_id":"m1"},"body":{"msgid":"m1"}}`),
		[]byte(`{"headers":{"req_id":"r2"},"errcode":0,"errmsg":""}`),
		[]byte(`{"cmd":"ping","errcode":40001,"errmsg":"invalid"}`),
		[]byte(`{"headers":{},"body":null}`),
		[]byte(`{}`),
		[]byte(`null`),
		[]byte(`{`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		var fr Frame
		if err := jsonx.Unmarshal(data, &fr); err != nil {
			return
		}
		raw1, err := jsonx.Marshal(fr)
		if err != nil {
			t.Fatalf("Marshal(Frame): %v", err)
		}
		raw2, err := jsonx.Marshal(fr)
		if err != nil {
			t.Fatalf("Marshal(Frame) second: %v", err)
		}
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("Frame encoding not deterministic:\n%s\n%s", raw1, raw2)
		}
		if fr.ok() != (fr.ErrCode == nil || *fr.ErrCode == 0) {
			t.Fatalf("Frame.ok mismatch: %+v", fr)
		}
	})
}

func FuzzWechatCryptoDecrypt(f *testing.F) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte('k' + i%7)
	}
	c, err := newWXCrypt("token", base64.StdEncoding.EncodeToString(key))
	if err != nil {
		f.Fatalf("newWXCrypt: %v", err)
	}
	for _, seed := range []string{
		"",
		"invalid base64 !!!",
		"AAAA",
		base64.StdEncoding.EncodeToString(make([]byte, 16)),
		base64.StdEncoding.EncodeToString(make([]byte, 32)),
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 48)),
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		enc := string(data)
		out1, err1 := c.decrypt(enc)
		out2, err2 := c.decrypt(enc)
		if (err1 == nil) != (err2 == nil) || out1 != out2 {
			t.Fatalf("decrypt not deterministic: %q/%v vs %q/%v", out1, err1, out2, err2)
		}
		if unpadded, err := unpad(data, wecomPadBlockSize); err == nil {
			if len(unpadded) >= len(data) {
				t.Fatalf("unpad accepted non-shrinking padding: len %d -> %d", len(data), len(unpadded))
			}
			n := int(data[len(data)-1])
			if len(unpadded) != len(data)-n {
				t.Fatalf("unpad length = %d, want %d", len(unpadded), len(data)-n)
			}
		}
		// Full encrypt -> sign -> decrypt round trip must preserve the message.
		msg := string(data)
		cipher, err := c.Encrypt(msg)
		if err != nil {
			t.Fatalf("Encrypt(%d bytes): %v", len(msg), err)
		}
		sig := c.Signature("1700000000", "nonce", cipher)
		got, err := c.DecryptMessage(sig, "1700000000", "nonce", cipher)
		if err != nil {
			t.Fatalf("DecryptMessage after Encrypt: %v", err)
		}
		if got != msg {
			t.Fatalf("round-trip plaintext mismatch: got %q want %q", got, msg)
		}
	})
}

func FuzzWechatMediaKeyDecode(f *testing.F) {
	for _, seed := range []string{
		"",
		"invalid",
		base64.StdEncoding.EncodeToString(make([]byte, 32)),
		base64.RawStdEncoding.EncodeToString(make([]byte, 32)),
		base64.StdEncoding.EncodeToString(make([]byte, 16)),
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		strings.Repeat("A", 43),
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		key1, err1 := decodeMediaKey(string(data))
		key2, err2 := decodeMediaKey(string(data))
		if (err1 == nil) != (err2 == nil) || !bytes.Equal(key1, key2) {
			t.Fatalf("decodeMediaKey not deterministic: %x/%v vs %x/%v", key1, err1, key2, err2)
		}
		if err1 == nil && len(key1) != 32 {
			t.Fatalf("decodeMediaKey returned %d bytes, want 32", len(key1))
		}
	})
}
