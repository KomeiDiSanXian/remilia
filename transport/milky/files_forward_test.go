package milky

// files_forward_test.go 覆盖 #185 的 Milky 群文件目录/移动与合并转发。

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/effect"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// milkyCalls 记录假 Milky 服务端收到的 action 请求体。
type milkyCalls struct {
	mu     sync.Mutex
	bodies map[string][][]byte
	order  []string
}

func (c *milkyCalls) record(action string, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.order = append(c.order, action)
	c.bodies[action] = append(c.bodies[action], raw)
	c.mu.Unlock()
}

func (c *milkyCalls) last(t *testing.T, action string) []byte {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	rows := c.bodies[action]
	if len(rows) == 0 {
		t.Fatalf("no request for %s (order %+v)", action, c.order)
	}
	return rows[len(rows)-1]
}

func (c *milkyCalls) count(action string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies[action])
}

// newMilkyFixture 起一个按 action 返回固定 JSON 的假 Milky 服务端；
// responses 里没有的 action 返回 HTTP 404，用于验证 ErrNotSupported。
func newMilkyFixture(t *testing.T, responses map[string]string) (*Adapter, *milkyCalls) {
	t.Helper()
	calls := &milkyCalls{bodies: map[string][][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := strings.TrimPrefix(r.URL.Path, "/api/")
		calls.record(action, r)
		body, ok := responses[action]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("no such action"))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	a, err := New(Config{
		Account: identity.AccountRef{Tenant: "t", Platform: "milky", Account: "10001"},
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a, calls
}

func okData(data string) string {
	return `{"status":"ok","retcode":0,"data":` + data + `}`
}

// TestMilkyGroupFilesAndFolders 覆盖 get_group_files 的文件/文件夹映射与
// upload/move/rename/delete/folder 系列 action 的参数。
func TestMilkyGroupFilesAndFolders(t *testing.T) {
	a, calls := newMilkyFixture(t, map[string]string{
		"get_group_files": okData(`{
			"files":[{"group_id":20002,"file_id":"f1","file_name":"a.txt","parent_folder_id":"d1",
				"file_size":12,"uploaded_time":1700000000,"uploader_id":7}],
			"folders":[{"group_id":20002,"folder_id":"d1","folder_name":"docs","parent_folder_id":"",
				"created_time":1700000001,"creator_id":7,"file_count":1}]
		}`),
		"upload_group_file":           okData(`{"file_id":"f9"}`),
		"get_group_file_download_url": okData(`{"download_url":"https://cdn.example.com/f1"}`),
		"delete_group_file":           okData(`{}`),
		"move_group_file":             okData(`{}`),
		"rename_group_file":           okData(`{}`),
		"create_group_folder":         okData(`{"folder_id":"d2"}`),
		"rename_group_folder":         okData(`{}`),
		"delete_group_folder":         okData(`{}`),
	})
	ctx := context.Background()

	files, err := a.ListGroupFiles(ctx, "20002", "d1")
	if err != nil {
		t.Fatalf("ListGroupFiles: %v", err)
	}
	if len(files) != 1 || files[0].ID != "f1" || files[0].Name != "a.txt" ||
		files[0].Size != 12 || files[0].Uploader != "7" ||
		!files[0].UploadTime.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("files = %+v", files)
	}
	var listParams struct {
		GroupID  int64  `json:"group_id"`
		FolderID string `json:"parent_folder_id"`
	}
	if err := jsonx.Unmarshal(calls.last(t, "get_group_files"), &listParams); err != nil {
		t.Fatalf("decode list params: %v", err)
	}
	if listParams.GroupID != 20002 || listParams.FolderID != "d1" {
		t.Fatalf("list params = %+v", listParams)
	}

	folders, err := a.ListGroupFolders(ctx, "20002", "")
	if err != nil {
		t.Fatalf("ListGroupFolders: %v", err)
	}
	if len(folders) != 1 || folders[0].ID != "d1" || folders[0].Name != "docs" ||
		folders[0].FileCount != 1 || folders[0].Creator != "7" ||
		!folders[0].CreatedAt.Equal(time.Unix(1700000001, 0)) {
		t.Fatalf("folders = %+v", folders)
	}
	if calls.count("get_group_files") != 2 {
		t.Fatalf("get_group_files calls = %d, want 2", calls.count("get_group_files"))
	}

	var upload struct {
		GroupID  int64  `json:"group_id"`
		FolderID string `json:"parent_folder_id"`
		FileURI  string `json:"file_uri"`
		FileName string `json:"file_name"`
	}
	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{
		Data: []byte("hello"), Name: "b.txt", FolderID: "d1",
	}); err != nil {
		t.Fatalf("UploadGroupFile: %v", err)
	}
	if err := jsonx.Unmarshal(calls.last(t, "upload_group_file"), &upload); err != nil {
		t.Fatalf("decode upload: %v", err)
	}
	if upload.GroupID != 20002 || upload.FolderID != "d1" || upload.FileName != "b.txt" ||
		upload.FileURI != milkyBase64Prefix+base64.StdEncoding.EncodeToString([]byte("hello")) {
		t.Fatalf("upload = %+v", upload)
	}

	url, err := a.GetGroupFileURL(ctx, "20002", "f1")
	if err != nil || url != "https://cdn.example.com/f1" {
		t.Fatalf("GetGroupFileURL = %q %v", url, err)
	}
	if err := a.DeleteGroupFile(ctx, "20002", "f1"); err != nil {
		t.Fatalf("DeleteGroupFile: %v", err)
	}

	var move struct {
		FileID     string `json:"file_id"`
		Parent     string `json:"parent_folder_id"`
		Target     string `json:"target_folder_id"`
		GroupIDRaw int64  `json:"group_id"`
	}
	if err := a.MoveGroupFile(ctx, "20002", "f1", "d1", "d2"); err != nil {
		t.Fatalf("MoveGroupFile: %v", err)
	}
	if err := jsonx.Unmarshal(calls.last(t, "move_group_file"), &move); err != nil {
		t.Fatalf("decode move: %v", err)
	}
	if move.GroupIDRaw != 20002 || move.FileID != "f1" || move.Parent != "d1" || move.Target != "d2" {
		t.Fatalf("move = %+v", move)
	}

	var rename struct {
		NewName string `json:"new_file_name"`
	}
	if err := a.RenameGroupFile(ctx, "20002", "f1", "d1", "c.txt"); err != nil {
		t.Fatalf("RenameGroupFile: %v", err)
	}
	if err := jsonx.Unmarshal(calls.last(t, "rename_group_file"), &rename); err != nil {
		t.Fatalf("decode rename: %v", err)
	}
	if rename.NewName != "c.txt" {
		t.Fatalf("rename = %+v", rename)
	}

	folderID, err := a.CreateGroupFolder(ctx, "20002", "docs2")
	if err != nil || folderID != "d2" {
		t.Fatalf("CreateGroupFolder = %q %v", folderID, err)
	}
	if err := a.RenameGroupFolder(ctx, "20002", "d2", "docs3"); err != nil {
		t.Fatalf("RenameGroupFolder: %v", err)
	}
	if err := a.DeleteGroupFolder(ctx, "20002", "d2"); err != nil {
		t.Fatalf("DeleteGroupFolder: %v", err)
	}
}

// TestMilkyUploadGroupFileSources 覆盖 Data > URL > Path 三种来源与错误路径。
func TestMilkyUploadGroupFileSources(t *testing.T) {
	a, calls := newMilkyFixture(t, map[string]string{
		"upload_group_file": okData(`{"file_id":"f9"}`),
	})
	ctx := context.Background()

	path := filepath.Join(t.TempDir(), "local.txt")
	if err := os.WriteFile(path, []byte("local"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	var upload struct {
		FileURI  string `json:"file_uri"`
		FileName string `json:"file_name"`
	}
	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{Path: path}); err != nil {
		t.Fatalf("UploadGroupFile path: %v", err)
	}
	if err := jsonx.Unmarshal(calls.last(t, "upload_group_file"), &upload); err != nil {
		t.Fatalf("decode upload: %v", err)
	}
	if upload.FileName != "local.txt" || !strings.HasPrefix(upload.FileURI, milkyBase64Prefix) {
		t.Fatalf("path upload = %+v", upload)
	}

	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{URL: "https://example.com/x.bin", Name: "x.bin"}); err != nil {
		t.Fatalf("UploadGroupFile url: %v", err)
	}
	if err := jsonx.Unmarshal(calls.last(t, "upload_group_file"), &upload); err != nil {
		t.Fatalf("decode upload: %v", err)
	}
	if upload.FileURI != "https://example.com/x.bin" || upload.FileName != "x.bin" {
		t.Fatalf("url upload = %+v", upload)
	}

	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{Data: []byte("x")}); err == nil {
		t.Fatal("data upload without name must fail")
	}
	if err := a.UploadGroupFile(ctx, "20002", transport.GroupFileUpload{}); err == nil {
		t.Fatal("empty upload must fail")
	}
	if err := a.UploadGroupFile(ctx, "bad-id", transport.GroupFileUpload{Data: []byte("x"), Name: "x"}); err == nil {
		t.Fatal("invalid group id must fail")
	}
	if err := a.DeleteGroupFile(ctx, "20002", ""); err == nil {
		t.Fatal("empty file id must fail")
	}
	if _, err := a.GetGroupFileURL(ctx, "20002", ""); err == nil {
		t.Fatal("empty file id must fail")
	}
	if err := a.RenameGroupFile(ctx, "20002", "f1", "", ""); err == nil {
		t.Fatal("empty new name must fail")
	}
	if _, err := a.CreateGroupFolder(ctx, "20002", " "); err == nil {
		t.Fatal("empty folder name must fail")
	}
}

// TestMilkyGroupFilesUnsupported 覆盖“服务端没有该 action”的降级语义：
// HTTP 404 与 retcode=1404 都必须被识别为 transport.ErrNotSupported。
func TestMilkyGroupFilesUnsupported(t *testing.T) {
	a, _ := newMilkyFixture(t, map[string]string{})
	ctx := context.Background()
	if _, err := a.ListGroupFiles(ctx, "20002", ""); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("ListGroupFiles err = %v, want ErrNotSupported", err)
	}
	if _, err := a.CreateGroupFolder(ctx, "20002", "docs"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("CreateGroupFolder err = %v, want ErrNotSupported", err)
	}
	if _, err := a.ResolveForward(ctx, "fwd-1"); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("ResolveForward err = %v, want ErrNotSupported", err)
	}

	// 有些实现用 200 + retcode 报“未知动作”。
	fallback, _ := newMilkyFixture(t, map[string]string{
		"get_group_files": `{"status":"failed","retcode":1404,"message":"unknown action"}`,
	})
	if _, err := fallback.ListGroupFiles(ctx, "20002", ""); !errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("retcode 1404 err = %v, want ErrNotSupported", err)
	}
	// 普通业务错误不能被当成不支持。
	business, _ := newMilkyFixture(t, map[string]string{
		"get_group_files": `{"status":"failed","retcode":-1,"message":"permission denied"}`,
	})
	err := func() error {
		_, err := business.ListGroupFiles(ctx, "20002", "")
		return err
	}()
	if err == nil || errors.Is(err, transport.ErrNotSupported) {
		t.Fatalf("business err = %v, want plain error", err)
	}
}

// TestMilkyForwardSendAndResolve 覆盖 outbound forward 段的编码、发送与
// get_forwarded_messages 展开。
func TestMilkyForwardSendAndResolve(t *testing.T) {
	a, calls := newMilkyFixture(t, map[string]string{
		"send_group_message": okData(`{"message_seq":77,"time":1700000000}`),
		"get_forwarded_messages": okData(`{"messages":[
			{"message_seq":1,"sender_name":"alice","time":1700000000,"segments":[
				{"type":"text","data":{"text":"hi"}},
				{"type":"image","data":{"resource_id":"img-1"}}
			]},
			{"message_seq":2,"sender_name":"bob","segments":[{"type":"mention","data":{"user_id":42}}]},
			{"message_seq":3,"sender_name":"carol","segments":[]}
		]}`),
	})
	ctx := context.Background()

	cmd, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Forward: []effect.ForwardNode{
			{
				UserID: "7",
				Name:   "alice",
				Segments: []event.Segment{
					{Type: event.SegmentText, Text: "hello"},
					{Type: event.SegmentImage, URL: "https://example.com/a.png"},
				},
			},
			{Name: "fallback text"},
		}},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var command struct {
		Method string `json:"method"`
		Params struct {
			Message []struct {
				Type string `json:"type"`
				Data struct {
					Messages []struct {
						UserID     int64  `json:"user_id"`
						SenderName string `json:"sender_name"`
						Segments   []struct {
							Type string `json:"type"`
							Data struct {
								Text string `json:"text"`
							} `json:"data"`
						} `json:"segments"`
					} `json:"messages"`
				} `json:"data"`
			} `json:"message"`
		} `json:"params"`
	}
	if err := jsonx.Unmarshal(cmd.Payload, &command); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	if command.Method != "send_group_message" {
		t.Fatalf("method = %q", command.Method)
	}
	if len(command.Params.Message) != 1 || command.Params.Message[0].Type != "forward" {
		t.Fatalf("message = %+v", command.Params.Message)
	}
	nodes := command.Params.Message[0].Data.Messages
	if len(nodes) != 2 {
		t.Fatalf("nodes = %+v", nodes)
	}
	if nodes[0].UserID != 7 || nodes[0].SenderName != "alice" || len(nodes[0].Segments) != 2 ||
		nodes[0].Segments[0].Type != "text" || nodes[0].Segments[0].Data.Text != "hello" ||
		nodes[0].Segments[1].Type != "image" {
		t.Fatalf("node[0] = %+v", nodes[0])
	}
	if nodes[1].SenderName != "fallback text" || len(nodes[1].Segments) != 1 ||
		nodes[1].Segments[0].Type != "text" || nodes[1].Segments[0].Data.Text != "fallback text" {
		t.Fatalf("node[1] = %+v", nodes[1])
	}

	receipt, err := a.Send(ctx, cmd)
	if err != nil || receipt != "77" {
		t.Fatalf("Send = %q %v", receipt, err)
	}

	resolved, err := a.ResolveForward(ctx, "fwd-1")
	if err != nil {
		t.Fatalf("ResolveForward: %v", err)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved = %+v", resolved)
	}
	if resolved[0].Name != "alice" || len(resolved[0].Segments) != 2 ||
		resolved[0].Segments[0].Text != "hi" ||
		resolved[0].Segments[1].Type != event.SegmentImage || resolved[0].Segments[1].URL != "img-1" {
		t.Fatalf("resolved[0] = %+v", resolved[0])
	}
	if resolved[1].Name != "bob" || len(resolved[1].Segments) != 1 ||
		resolved[1].Segments[0].Type != event.SegmentMention || resolved[1].Segments[0].UserID != "42" {
		t.Fatalf("resolved[1] = %+v", resolved[1])
	}
	var resolveParams struct {
		ForwardID string `json:"forward_id"`
	}
	if err := jsonx.Unmarshal(calls.last(t, "get_forwarded_messages"), &resolveParams); err != nil {
		t.Fatalf("decode resolve params: %v", err)
	}
	if resolveParams.ForwardID != "fwd-1" {
		t.Fatalf("forward_id = %q", resolveParams.ForwardID)
	}

	if _, err := a.ResolveForward(ctx, " "); err == nil {
		t.Fatal("empty forward id must fail")
	}
	if _, err := a.Encode(effect.Effect{
		Action: effect.ActionSend,
		Chat:   event.Chat{ID: "20002", IsGroup: true},
		Message: effect.Message{Forward: []effect.ForwardNode{{
			Segments: []event.Segment{{Type: event.SegmentFile, Name: "x.bin"}},
		}}},
	}); err == nil {
		t.Fatal("forward node without sendable segments must fail to encode")
	}
}

// TestMilkyAdvancedCapabilities 锁定 #185 的能力声明与可选接口断言。
func TestMilkyAdvancedCapabilities(t *testing.T) {
	a, _ := newMilkyFixture(t, map[string]string{})
	caps := a.Capabilities()
	if !caps.Forward || !caps.GroupFiles || !caps.GroupFolders {
		t.Fatalf("capabilities = %+v", caps)
	}
	var platform any = a
	if _, ok := transport.As[transport.GroupFileManager](platform); !ok {
		t.Fatal("milky must implement GroupFileManager")
	}
	if _, ok := transport.As[transport.GroupFolderManager](platform); !ok {
		t.Fatal("milky must implement GroupFolderManager")
	}
	if _, ok := transport.As[transport.GroupFileMover](platform); !ok {
		t.Fatal("milky must implement GroupFileMover")
	}
	if _, ok := transport.As[transport.ForwardResolver](platform); !ok {
		t.Fatal("milky must implement ForwardResolver")
	}
}
