package qq

import (
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

func parityQQAdapter() *Adapter {
	return &Adapter{
		cfg:     Config{Account: identity.AccountRef{Tenant: "t", Platform: "qq", Account: "1"}},
		tickets: make(map[string]*ticket),
	}
}

// BenchmarkParityQQDecode 测量 QQ 官方 Webhook/Gateway 事件解码：单个
// goroutine，3 组固定 JSON 负载（群文本、群图片引用、ARK 卡片），每次迭代
// 调用 Adapter.Decode，测量 JSON 解码、媒体/时间解析与 Event 构造的延迟和分配。
func BenchmarkParityQQDecode(b *testing.B) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			"GroupText",
			`{"id":"ev-1","op":0,"t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"msg-1","content":" \u003c@123\u003e /ping","timestamp":"2026-11-19T15:46:43+08:00","author":{"id":"u1","user_openid":"u1","member_openid":"u1","username":"user","member_nickname":"nick","member_role":"member","bot":false},"group_id":"g1","group_openid":"g1","message_type":0}}`,
		},
		{
			"GroupImageRef",
			`{"id":"ev-2","op":0,"t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"msg-2","content":" \u003c@123\u003e 看图","timestamp":"2026-11-19T15:46:45+08:00","author":{"id":"u1","user_openid":"u1","member_openid":"u1","username":"user","member_nickname":"nick","member_role":"member","bot":false},"group_id":"g1","group_openid":"g1","message_scene":{"source":"default","ext":["ref_msg_idx=REFIDX_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","msg_idx=REFIDX_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","auth_token=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"]},"message_type":103,"parallel_message":{"msg_nodes":[{"message_type":0,"content":"@bot [图片]看看这个"}]},"msg_elements":[{"msg_idx":"REFIDX_bbbb","message_type":103,"content":" 看图","attachments":[{"url":"https://multimedia.nt.qq.com.cn/download?appid=1407&fileid=EhS5i61MQGoBOjJz8Yp_oe8MYCXHFhiNogEg_woo7OGmuMSTmAMyBHByb2RQgL2jAVoQzBBj704Vo_iCY-_XlC8tHHoCciSCAQJuag&rkey=CAISONPsN0nSR8aLOlJB1YdVOn2AVAjpvckZP_O2UmwQLW_Qibl8L9i8XQrYTHCWzklMke27A4hxSS7N&spec=0","filename":"86C4DFFF2B47DD69F01C0E9E14A7B31C.png","width":342,"height":437,"size":20749,"content_type":"image/png","content":""}]}],"union_group_openid":"g1"}}`,
		},
		{
			"GroupArkCard",
			`{"id":"ev-3","op":0,"t":"GROUP_AT_MESSAGE_CREATE","d":{"id":"msg-3","content":"[卡片消息] 小程序\n摘要: [QQ小程序]战地小剧场\nsource: 哔哩哔哩","timestamp":"2026-11-19T15:46:45+08:00","author":{"id":"u1","user_openid":"u1","member_openid":"u1","username":"user","member_nickname":"nick","member_role":"member","bot":false},"group_id":"g1","group_openid":"g1","message_type":3,"ark_data":{"prompt":"[QQ小程序]战地小剧场","ark_type":"miniapp","ark_name":"小程序","fields":{"preview":"https://qq.ugcimg.cn/v1/90l2fj452ueusetgle7i3le8frdpemfh13cfpqeul0f4agfvd5iorm7q9g3njok2kjdha3ov8qst4mlh394ro440i9me4jgc47dsp8ag3deqhfqakk2gmjcrlc1p3i4a/e9vf2tsqr6j29hl2kodb3vahlc","source":"哔哩哔哩","source_logo":"https://open.gtimg.cn/open/app_icon/00/95/17/76/100951776_100_m.png?t=1793254752","title":"[战地小剧场]张将军这下真的玩大了"}}}}`,
		},
	}
	for _, c := range cases {
		raw := []byte(c.raw)
		b.Run(c.name, func(b *testing.B) {
			a := parityQQAdapter()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := a.Decode(transport.Delivery{
					Receipt: transport.Receipt("r-" + c.name),
					Raw:     transport.RawEvent{Payload: raw},
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
