package qq

// inbound_video_test.go 回归 #881：QQ 视频以 content_type=file + .mp4 下发。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// TestQQAttachmentVideoFileClassification881 覆盖附件分类表：明确 image/voice/
// video 类型不变，通用 file + 视频扩展名推断为 SegmentVideo 并归一化 MIME，
// 普通文件/未知扩展名/空文件名仍为 SegmentFile 且元数据不变。
func TestQQAttachmentVideoFileClassification881(t *testing.T) {
	a, _ := newAdapter(t, &fakeQQ{})
	cases := []struct {
		name       string
		attachment string
		wantType   event.SegmentType
		wantMIME   string
	}{
		{"image", `{"content_type":"image/png","url":"https://e/a.png","filename":"a.png","size":10}`, event.SegmentImage, "image/png"},
		{"voice", `{"content_type":"voice","url":"https://e/a.silk","filename":"a.silk","size":11}`, event.SegmentAudio, "voice"},
		{"video-mp4", `{"content_type":"video/mp4","url":"https://e/v.mp4","filename":"v.mp4","size":12}`, event.SegmentVideo, "video/mp4"},
		{"file-mp4-live", `{"content_type":"file","url":"https://e/clip.mp4","filename":"238a3d2462225e3d1e95a880a703f7ef.mp4","size":1517098}`, event.SegmentVideo, "video/mp4"},
		{"file-mp4-upper", `{"content_type":"file","url":"https://e/CLIP.MP4","filename":"CLIP.MP4","size":13}`, event.SegmentVideo, "video/mp4"},
		{"file-mov", `{"content_type":"file","url":"https://e/clip.mov","filename":"clip.mov","size":14}`, event.SegmentVideo, "video/quicktime"},
		{"generic-ttf", `{"content_type":"file","url":"https://e/font.ttf","filename":"font.ttf","size":15}`, event.SegmentFile, "file"},
		{"generic-txt", `{"content_type":"file","url":"https://e/a.txt","filename":"a.txt","size":16}`, event.SegmentFile, "file"},
		{"generic-zip", `{"content_type":"file","url":"https://e/a.zip","filename":"a.zip","size":17}`, event.SegmentFile, "file"},
		{"empty-filename", `{"content_type":"file","url":"https://e/x","filename":"","size":18}`, event.SegmentFile, "file"},
		{"octet-stream", `{"content_type":"application/octet-stream","url":"https://e/a.bin","filename":"a.bin","size":19}`, event.SegmentFile, "application/octet-stream"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"id":"m-att","content":"","timestamp":"2026-12-31T00:00:00Z",` +
				`"author":{"user_openid":"u1"},"attachments":[` + tc.attachment + `]}`)
			ev, err := a.Decode(transport.Delivery{
				Receipt: "r-att-881",
				Raw:     transport.RawEvent{Payload: payload, Headers: map[string]string{"t": "C2C_MESSAGE_CREATE", "id": "evt-att-881"}},
			})
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			var media []event.Segment
			for _, seg := range ev.Segments {
				if seg.Type != event.SegmentText {
					media = append(media, seg)
				}
			}
			if len(media) != 1 {
				t.Fatalf("media segments = %+v, want 1", ev.Segments)
			}
			if media[0].Type != tc.wantType || media[0].MIME != tc.wantMIME {
				t.Fatalf("segment = %+v, want type=%s mime=%s", media[0], tc.wantType, tc.wantMIME)
			}
			if media[0].Name == "" && tc.name != "empty-filename" {
				t.Fatalf("segment metadata lost: %+v", media[0])
			}
			if media[0].URL == "" || media[0].Size == 0 {
				t.Fatalf("segment url/size lost: %+v", media[0])
			}
		})
	}
}

// TestQQInboundVideoFileLiveShapes881 覆盖 2026-12-31 现场 C2C 与群全量消息
// 原始形态（content_type=file + .mp4），并确认下载仍返回匹配的 sha256。
func TestQQInboundVideoFileLiveShapes881(t *testing.T) {
	const videoBytes = "\x00\x00\x00\x18ftypmp42qq-live-video-881"
	payload := []byte(videoBytes)
	srv := newTestMediaServer(t, payload)
	aDl := qqMediaAdapter(t, srv.URL, srv.Client())

	a, _ := newAdapter(t, &fakeQQ{})
	shapes := []struct {
		name      string
		eventType string
		body      string
	}{
		{
			name:      "c2c",
			eventType: "C2C_MESSAGE_CREATE",
			body:      `{"id":"msg-c2c-video","content":"","timestamp":"2026-12-31T00:00:00Z","author":{"user_openid":"u1"},"attachments":[{"content_type":"file","filename":"238a3d2462225e3d1e95a880a703f7ef.mp4","size":1517098,"url":"` + srv.URL + `/live.mp4"}]}`,
		},
		{
			name:      "group-full",
			eventType: "GROUP_MESSAGE_CREATE",
			body:      `{"id":"msg-group-video","content":"","timestamp":"2026-12-31T00:00:00Z","group_openid":"g1","author":{"member_openid":"u1"},"attachments":[{"content_type":"file","filename":"238a3d2462225e3d1e95a880a703f7ef.mp4","size":1517098,"url":"` + srv.URL + `/live.mp4"}]}`,
		},
		{
			name:      "group-at",
			eventType: "GROUP_AT_MESSAGE_CREATE",
			body:      `{"id":"msg-group-at-video","content":"<@!bot>","timestamp":"2026-12-31T00:00:00Z","group_openid":"g1","author":{"member_openid":"u1"},"attachments":[{"content_type":"file","filename":"238a3d2462225e3d1e95a880a703f7ef.mp4","size":1517098,"url":"` + srv.URL + `/live.mp4"}]}`,
		},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			ev, err := a.Decode(transport.Delivery{
				Receipt: transport.Receipt("r-video-" + shape.name),
				Raw: transport.RawEvent{
					Payload: []byte(shape.body),
					Headers: map[string]string{"t": shape.eventType, "id": "evt-video-" + shape.name},
				},
			})
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			var video *event.Segment
			for i := range ev.Segments {
				if ev.Segments[i].Type == event.SegmentVideo {
					video = &ev.Segments[i]
				}
			}
			if video == nil || video.MIME != "video/mp4" || video.Name != "238a3d2462225e3d1e95a880a703f7ef.mp4" ||
				video.Size != 1517098 || video.URL != srv.URL+"/live.mp4" {
				t.Fatalf("video segment = %+v (segments=%+v)", video, ev.Segments)
			}
			res, err := aDl.DownloadInboundMedia(context.Background(), transport.MediaDownloadRequest{
				URL: video.URL, MIME: video.MIME, Filename: video.Name,
			})
			if err != nil {
				t.Fatalf("DownloadInboundMedia: %v", err)
			}
			if res.Hash != qqHash(payload) || res.Size != int64(len(payload)) || res.MIME != "video/mp4" {
				t.Fatalf("download result = %+v, want hash=%s size=%d mime=video/mp4", res, qqHash(payload), len(payload))
			}
		})
	}
}

func newTestMediaServer(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"media-tok-881","expires_in":3600}`))
		case "/live.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}
