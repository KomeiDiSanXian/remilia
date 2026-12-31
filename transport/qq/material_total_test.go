package qq

// material_total_test.go 回归 #875：QQ 素材列表响应把 total 返回为 JSON 字符串。

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestQQMaterialListTotalString875 覆盖真实失败形态 total:"0"/"12"、数字 total、
// 缺省 total 与畸形 images，并确认 GetMaterial 能从字符串 total 列表中找到素材。
func TestQQMaterialListTotalString875(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantLen int
		wantID  string
		wantErr string
	}{
		{
			name:    "string-zero-live",
			body:    `{"total":"0","images":[],"next_cursor":""}`,
			wantLen: 0,
		},
		{
			name:    "string-nonempty",
			body:    `{"total":"12","images":[{"image_id":"img-1","url":"qqbot-media://image/v1/a","file_name":"a.png","created_at":1700000000}],"next_cursor":""}`,
			wantLen: 1,
			wantID:  "img-1",
		},
		{
			name:    "numeric-total",
			body:    `{"total":1,"images":[{"image_id":"img-num","url":"qqbot-media://image/v1/b","file_name":"b.jpg"}],"next_cursor":""}`,
			wantLen: 1,
			wantID:  "img-num",
		},
		{
			name:    "missing-total",
			body:    `{"images":[{"image_id":"img-missing","url":"qqbot-media://image/v1/c","file_name":"c.gif"}],"next_cursor":""}`,
			wantLen: 1,
			wantID:  "img-missing",
		},
		{
			name:    "string-timestamps-live",
			body:    `{"total":"1","images":[{"image_id":"img-live","url":"qqbot-media://image/v1/live","file_name":"live.png","created_at":"1767225600","expires_at":"1775001600"}],"next_cursor":""}`,
			wantLen: 1,
			wantID:  "img-live",
		},
		{
			name:    "malformed-images",
			body:    `{"total":"0","images":"not-an-array","next_cursor":""}`,
			wantErr: "decode material list",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			a, _ := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v2/media-images" || r.Method != http.MethodGet {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(body))
			})
			ctx := context.Background()
			list, err := a.ListMaterials(ctx)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ListMaterials err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ListMaterials: %v", err)
			}
			if len(list) != tc.wantLen {
				t.Fatalf("list len = %d, want %d (%+v)", len(list), tc.wantLen, list)
			}
			if tc.name == "string-timestamps-live" && list[0].CreatedAt.Unix() != 1767225600 {
				t.Fatalf("CreatedAt = %v, want unix 1767225600", list[0].CreatedAt)
			}
			if tc.wantID != "" {
				got, err := a.GetMaterial(ctx, tc.wantID)
				if err != nil || got.ID != tc.wantID {
					t.Fatalf("GetMaterial(%q) = %+v %v", tc.wantID, got, err)
				}
			}
		})
	}
}

// TestQQMaterialPaginationWithStringTotal875 确认 total 为字符串时仍按 next_cursor
// 自动翻页并去重返回全部图片，不因 total 类型失败。
func TestQQMaterialPaginationWithStringTotal875(t *testing.T) {
	a, _ := newQQGroupAdapter830(t, time.Unix(1700000000, 0), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/media-images" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("cursor") {
		case "":
			_, _ = w.Write([]byte(`{"total":"2","images":[{"image_id":"img-1","url":"u1","file_name":"a.png"}],"next_cursor":"p2"}`))
		case "p2":
			_, _ = w.Write([]byte(`{"total":"2","images":[{"image_id":"img-2","url":"u2","file_name":"b.png"}],"next_cursor":""}`))
		default:
			http.NotFound(w, r)
		}
	})
	list, err := a.ListMaterials(context.Background())
	if err != nil {
		t.Fatalf("ListMaterials: %v", err)
	}
	if len(list) != 2 || list[0].ID != "img-1" || list[1].ID != "img-2" {
		t.Fatalf("list = %+v, want img-1,img-2", list)
	}
}
