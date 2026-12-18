package onebot

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
)

func parityAdapter() *Adapter {
	return &Adapter{cfg: Config{Account: identity.AccountRef{Tenant: "t", Platform: "onebot", Account: "1"}}}
}

// BenchmarkParityOneBotDecode 测量 OneBot 事件解析：单个 goroutine，3 组
// 固定 JSON 负载（私聊文本、群 @+文本、群图片+文本），每次迭代执行
// parseDelivery + Decode，测量 JSON 解码、segment/CQ 映射与 Event 构造的
// 延迟和分配。
func BenchmarkParityOneBotDecode(b *testing.B) {
	a := parityAdapter()
	cases := []struct {
		name string
		raw  string
	}{
		{
			"PrivateText",
			`{"post_type":"message","message_type":"private","sub_type":"friend","message_id":1,"user_id":100,"message":"hello","raw_message":"hello","time":1700000000,"self_id":1,"sender":{"user_id":100,"nickname":"n"}}`,
		},
		{
			"GroupAtText",
			`{"post_type":"message","message_type":"group","sub_type":"normal","message_id":2,"group_id":200,"user_id":100,"message":[{"type":"at","data":{"qq":"1"}},{"type":"text","data":{"text":" hello world"}}],"raw_message":"[CQ:at,qq=1] hello world","time":1700000000,"self_id":1,"sender":{"user_id":100,"nickname":"n","card":"c","role":"member"}}`,
		},
		{
			"GroupImageText",
			`{"post_type":"message","message_type":"group","sub_type":"normal","message_id":3,"group_id":200,"user_id":100,"message":[{"type":"image","data":{"file":"a.jpg","url":"https://example.com/a.jpg"}},{"type":"text","data":{"text":" look"}}],"raw_message":"[CQ:image,file=a.jpg] look","time":1700000000,"self_id":1,"sender":{"user_id":100,"nickname":"n","role":"admin"}}`,
		},
	}
	for _, c := range cases {
		payload := []byte(c.raw)
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				d, err := a.parseDelivery(payload)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := a.Decode(d); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
