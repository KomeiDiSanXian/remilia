//go:build live

package qq

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

type liveManagementOptions struct {
	GroupID   string `json:"group_id,omitempty"`
	UserID    string `json:"user_id,omitempty"` // C2C user_openid
	MemberID  string `json:"member_id,omitempty"`
	Mutations bool   `json:"mutations,omitempty"`
}

func liveRunManagementProbe(ctx context.Context, a *Adapter, st *liveState, dir string, opts liveManagementOptions) []liveResult {
	var out []liveResult
	add := func(r liveResult) {
		if r.At.IsZero() {
			r.At = time.Now().UTC()
		}
		r.Category = "management"
		out = append(out, r)
	}

	groupID := strings.TrimSpace(opts.GroupID)
	userID := strings.TrimSpace(opts.UserID)
	memberID := strings.TrimSpace(opts.MemberID)
	if groupID == "" {
		if m := st.LatestMessage("group"); m != nil {
			groupID = m.ChatID
			if memberID == "" {
				memberID = m.SenderID
			}
		}
	}
	if userID == "" {
		if m := st.LatestMessage("c2c"); m != nil {
			userID = m.SenderID
		}
	}
	if memberID == "" {
		if m := st.LatestMessage("group"); m != nil {
			memberID = m.SenderID
		}
	}

	// 本地能力/不支持接口
	{
		_, err := a.GetJoinedGroups(ctx)
		r := liveResult{Name: "GetJoinedGroups", Expected: "ErrNotSupported"}
		if errors.Is(err, transport.ErrNotSupported) {
			r.OK, r.Status, r.Detail = true, "pass", "ErrNotSupported"
		} else {
			r.Status, r.Error = "fail", fmt.Sprintf("want ErrNotSupported, got %v", err)
		}
		add(r)
	}
	add(liveManageCall(ctx, "SetAdmin", "ErrNotSupported", func(c context.Context) (any, error) {
		err := a.SetAdmin(c, groupID, memberID, true)
		return nil, err
	}, func(err error) bool { return errors.Is(err, transport.ErrNotSupported) }))
	add(liveManageCall(ctx, "MuteAll", "ErrNotSupported", func(c context.Context) (any, error) {
		err := a.MuteAll(c, groupID, true)
		return nil, err
	}, func(err error) bool { return errors.Is(err, transport.ErrNotSupported) }))

	// 机器人自身资料
	add(liveManageCall(ctx, "GetBotInfo", "success", func(c context.Context) (any, error) {
		p, err := a.GetBotInfo(c)
		return map[string]any{"id": p.ID, "name": p.DisplayName, "is_bot": p.IsBot, "share_url": p.ShareURL != ""}, err
	}, nil))

	// 群相关（只读 + 明确无效目标的调用）
	if groupID != "" {
		add(liveManageCall(ctx, "GetGroupInfo", "success", func(c context.Context) (any, error) {
			g, err := a.GetGroupInfo(c, groupID)
			return map[string]any{"id": g.ID, "name": g.Name, "members": g.MemberCount, "owner_id": g.OwnerID}, err
		}, nil))
		add(liveManageCall(ctx, "GetGroupBotState", "success", func(c context.Context) (any, error) {
			s, err := a.GetGroupBotState(c, groupID)
			return map[string]any{"member_id": s.MemberID, "role": s.Role, "allow_proactive_msg": s.AllowProactiveMsg, "recv_msg_setting": s.RecvMsgSetting, "admin_permissions": len(s.AdminPermissions)}, err
		}, nil))
		add(liveManageCall(ctx, "GetGroupMemberList", "success", func(c context.Context) (any, error) {
			list, err := a.GetGroupMemberList(c, groupID)
			return map[string]any{"count": len(list)}, err
		}, nil))
		if memberID != "" {
			add(liveManageCall(ctx, "GetGroupMember", "success", func(c context.Context) (any, error) {
				m, err := a.GetGroupMember(c, groupID, memberID)
				return map[string]any{"user_id": m.UserID, "name": m.DisplayName, "role": m.Role, "union_id_set": m.UnionID != ""}, err
			}, nil))
		}
		add(liveManageCall(ctx, "ListGroupAnnouncements", "either", func(c context.Context) (any, error) {
			list, err := a.ListGroupAnnouncements(c, groupID)
			return map[string]any{"count": len(list)}, err
		}, nil))
		add(liveManageCall(ctx, "ListGroupBlacklist", "either", func(c context.Context) (any, error) {
			list, err := a.ListGroupBlacklist(c, groupID)
			return map[string]any{"count": len(list)}, err
		}, nil))
		add(liveManageCall(ctx, "GetGroupMuteState", "either", func(c context.Context) (any, error) {
			s, err := a.GetGroupMuteState(c, groupID)
			return map[string]any{"global_mode": s.GlobalRule.Mode, "members": len(s.Members)}, err
		}, nil))
		add(liveManageCall(ctx, "ListGroupJoinRequests", "either", func(c context.Context) (any, error) {
			list, err := a.ListGroupJoinRequests(c, groupID)
			return map[string]any{"count": len(list)}, err
		}, nil))
		// 以下调用都使用不存在的目标，验证请求路径/错误映射，不应对真实成员产生副作用。
		const fakeID = "remilia-live-nonexistent-target"
		add(liveManageCall(ctx, "UpdateGroupBlacklist(fake,remove)", "either", func(c context.Context) (any, error) {
			failed, err := a.UpdateGroupBlacklist(c, groupID, []string{fakeID}, false)
			return map[string]any{"failed": failed}, err
		}, nil))
		add(liveManageCall(ctx, "KickMember(fake)", "either", func(c context.Context) (any, error) {
			return nil, a.KickMember(c, groupID, fakeID, false)
		}, nil))
		add(liveManageCall(ctx, "BanMember(fake)", "either", func(c context.Context) (any, error) {
			return nil, a.BanMember(c, groupID, fakeID, time.Minute)
		}, nil))
		add(liveManageCall(ctx, "DeleteMemberMessage(fake)", "either", func(c context.Context) (any, error) {
			return nil, a.DeleteMemberMessage(c, groupID, "remilia-live-nonexistent-message")
		}, nil))
		add(liveManageCall(ctx, "DecideGroupJoinRequest(fake)", "either", func(c context.Context) (any, error) {
			return nil, a.DecideGroupJoinRequest(c, groupID, fakeID, transport.GroupJoinDecision{Approve: false, RejectReason: "live test"})
		}, nil))
		add(liveManageCall(ctx, "ListJoinApprovalStrategies", "either", func(c context.Context) (any, error) {
			list, err := a.ListJoinApprovalStrategies(c)
			return map[string]any{"count": len(list)}, err
		}, nil))
		if opts.Mutations {
			out = append(out, liveManageStrategyMutations(ctx, a, groupID)...)
		}
	}

	// 用户信息
	if userID != "" {
		add(liveManageCall(ctx, "GetUserInfo(c2c)", "either", func(c context.Context) (any, error) {
			p, err := a.GetUserInfo(c, userID)
			return map[string]any{"id": p.ID, "name": p.DisplayName, "avatar_set": p.AvatarURL != "", "union_id_set": p.UnionID != "", "allow_proactive": p.AllowProactiveMsg}, err
		}, nil))
		add(liveManageCall(ctx, "GetUserAvatarURL(c2c)", "either", func(c context.Context) (any, error) {
			u, err := a.GetUserAvatarURL(c, userID)
			return map[string]any{"url_set": u != ""}, err
		}, nil))
	}
	if memberID != "" && memberID != userID {
		add(liveManageCall(ctx, "GetUserInfo(member)", "either", func(c context.Context) (any, error) {
			p, err := a.GetUserInfo(c, memberID)
			return map[string]any{"id": p.ID, "name": p.DisplayName, "allow_proactive": p.AllowProactiveMsg}, err
		}, nil))
	}

	// 素材库：上传/列表/查询/删除（自动清理）
	assets, _ := liveEnsureAssets(dir)
	if pngPath := assets["image_png"]; pngPath != "" {
		if data, err := os.ReadFile(pngPath); err == nil {
			var materialID string
			add(liveManageCall(ctx, "UploadMaterial", "either", func(c context.Context) (any, error) {
				m, err := a.UploadMaterial(c, transport.MaterialUpload{Data: data, Name: "remilia-live.png", MIME: "image/png"})
				if err == nil {
					materialID = m.ID
				}
				return map[string]any{"id": m.ID, "url_set": m.URL != "", "mime": m.MIME, "size": m.Size}, err
			}, nil))
			add(liveManageCall(ctx, "ListMaterials", "either", func(c context.Context) (any, error) {
				list, err := a.ListMaterials(c)
				return map[string]any{"count": len(list)}, err
			}, nil))
			if materialID != "" {
				add(liveManageCall(ctx, "GetMaterial", "success", func(c context.Context) (any, error) {
					m, err := a.GetMaterial(c, materialID)
					return map[string]any{"id": m.ID, "name": m.Name}, err
				}, nil))
				add(liveManageCall(ctx, "DeleteMaterial", "success", func(c context.Context) (any, error) {
					return nil, a.DeleteMaterial(c, materialID)
				}, nil))
			}
		}
	}

	// 机器人菜单与指令面板（默认只读）
	add(liveManageCall(ctx, "GetBotMenu", "either", func(c context.Context) (any, error) {
		m, err := a.GetBotMenu(c)
		return map[string]any{"version": m.Version, "has_menu": m.Menu != nil}, err
	}, nil))
	for _, scope := range []string{"c2c", "group", "channel", "dm"} {
		scope := scope
		add(liveManageCall(ctx, "ListCommandPanels("+scope+")", "either", func(c context.Context) (any, error) {
			list, err := a.ListCommandPanels(c, scope)
			ids := make([]string, 0, len(list))
			for _, item := range list {
				ids = append(ids, item.ID)
			}
			return map[string]any{"count": len(list), "ids": ids}, err
		}, nil))
	}
	if opts.Mutations && userID != "" {
		out = append(out, liveManagePanelMutations(ctx, a, userID)...)
	}

	liveRecordResult(dir, "management", out)
	return out
}

func liveManageStrategyMutations(ctx context.Context, a *Adapter, groupID string) []liveResult {
	var out []liveResult
	enabled := false
	var strategyID string
	res := liveManageCall(ctx, "CreateJoinApprovalStrategy", "either", func(c context.Context) (any, error) {
		s, err := a.CreateJoinApprovalStrategy(c, transport.JoinApprovalStrategyCreate{
			GroupOpenIDs: []string{groupID},
			Enabled:      &enabled,
			Remark:       "remilia live test (safe to delete)",
		})
		if err == nil {
			strategyID = s.ID
		}
		return map[string]any{"id": s.ID, "enabled": s.Enabled}, err
	}, nil)
	out = append(out, res)
	if strategyID == "" {
		return out
	}
	out = append(out, liveManageCall(ctx, "UpdateJoinApprovalStrategy", "either", func(c context.Context) (any, error) {
		s, err := a.UpdateJoinApprovalStrategy(c, strategyID, transport.JoinApprovalStrategyPatch{Remark: ptrString("remilia live test updated")})
		return map[string]any{"id": s.ID, "enabled": s.Enabled, "remark": s.Remark}, err
	}, nil))
	out = append(out, liveManageCall(ctx, "DeleteJoinApprovalStrategy(cleanup)", "either", func(c context.Context) (any, error) {
		return nil, a.DeleteJoinApprovalStrategy(c, strategyID)
	}, nil))
	return out
}

func liveManagePanelMutations(ctx context.Context, a *Adapter, userID string) []liveResult {
	var out []liveResult
	var panelID string
	out = append(out, liveManageCall(ctx, "CreateCommandPanel", "either", func(c context.Context) (any, error) {
		id, err := a.CreateCommandPanel(c, transport.CommandPanelCreate{
			Scope:       "c2c",
			TargetType:  "specific",
			UserOpenIDs: []string{userID},
			Panel: transport.CommandPanel{
				Remark: "remilia live test panel",
				Items:  []transport.CommandPanelItem{{Name: "/live", Desc: "live test command", Type: "command"}},
			},
		})
		if err == nil {
			panelID = id
		}
		return map[string]any{"id": id}, err
	}, nil))
	if panelID == "" {
		return out
	}
	out = append(out, liveManageCall(ctx, "GetCommandPanel", "either", func(c context.Context) (any, error) {
		r, err := a.GetCommandPanel(c, panelID)
		return map[string]any{"id": r.ID, "scope": r.Scope, "version": r.Version, "items": len(r.Panel.Items)}, err
	}, nil))
	out = append(out, liveManageCall(ctx, "UpdateCommandPanel", "either", func(c context.Context) (any, error) {
		v, err := a.UpdateCommandPanel(c, panelID, transport.CommandPanel{
			Remark: "remilia live test panel updated",
			Items:  []transport.CommandPanelItem{{Name: "/live2", Desc: "live test command 2", Type: "command"}},
		})
		return map[string]any{"version": v}, err
	}, nil))
	out = append(out, liveManageCall(ctx, "DeleteCommandPanel(cleanup)", "either", func(c context.Context) (any, error) {
		return nil, a.DeleteCommandPanel(c, panelID)
	}, nil))
	return out
}

func ptrString(s string) *string { return &s }

func liveManageCall(ctx context.Context, name, expect string, fn func(context.Context) (any, error), special func(error) bool) liveResult {
	res := liveResult{Name: name, Expected: expect, At: time.Now().UTC()}
	callCtx, cancel := context.WithTimeout(ctx, liveCallTimeout())
	defer cancel()
	start := time.Now()
	value, err := fn(callCtx)
	res.DurationMS = time.Since(start).Milliseconds()
	if value != nil {
		if m, ok := value.(map[string]any); ok {
			res.Data = m
		} else {
			raw, _ := jsonx.Marshal(value)
			var m map[string]any
			if jsonx.Unmarshal(raw, &m) == nil {
				res.Data = m
			}
		}
	}
	if err == nil {
		switch expect {
		case "success":
			res.OK, res.Status = true, "pass"
		case "ErrNotSupported":
			res.Status, res.Error = "fail", "expected ErrNotSupported but succeeded"
		case "either":
			res.OK, res.Status = true, "pass"
		}
		return res
	}
	res.Error = liveErrorString(err)
	if special != nil && special(err) {
		res.OK, res.Status = true, "pass"
		return res
	}
	switch expect {
	case "success":
		res.Status = "fail"
	case "ErrNotSupported":
		if errors.Is(err, transport.ErrNotSupported) {
			res.OK, res.Status = true, "pass"
		} else {
			res.Status = "fail"
		}
	case "either":
		res.OK, res.Status = true, "observed-error"
	}
	return res
}

type liveMediaOptions struct {
	MaxSamples int `json:"max_samples,omitempty"`
}

func liveRunMediaProbe(ctx context.Context, a *Adapter, st *liveState, dir string, opts liveMediaOptions) []liveResult {
	var out []liveResult
	add := func(r liveResult) {
		if r.At.IsZero() {
			r.At = time.Now().UTC()
		}
		r.Category = "media-download"
		out = append(out, r)
	}
	snap := st.Snapshot()
	maxSamples := opts.MaxSamples
	if maxSamples <= 0 {
		maxSamples = 20
	}
	seenURL := map[string]bool{}
	samples := 0
	for key, msg := range snap.Samples {
		if msg == nil || samples >= maxSamples {
			continue
		}
		for _, seg := range msg.Segments {
			if seg.URL == "" || seenURL[seg.URL] {
				continue
			}
			switch seg.Type {
			case event.SegmentImage, event.SegmentAudio, event.SegmentVideo, event.SegmentFile:
			default:
				continue
			}
			seenURL[seg.URL] = true
			samples++
			start := time.Now()
			callCtx, cancel := context.WithTimeout(ctx, liveCallTimeout())
			res, err := a.DownloadInboundMedia(callCtx, transport.MediaDownloadRequest{
				URL:      seg.URL,
				Filename: seg.Name,
				MIME:     seg.MIME,
			})
			cancel()
			r := liveResult{
				Name:       "DownloadInboundMedia:" + string(seg.Type) + ":" + key,
				Expected:   "success + sha256 matches",
				DurationMS: time.Since(start).Milliseconds(),
			}
			if err != nil {
				r.Status, r.Error = "fail", liveErrorString(err)
				add(r)
				continue
			}
			hashOK := liveSHA256Hex(res.Data) == res.Hash
			sizeOK := int64(len(res.Data)) == res.Size
			r.Data = map[string]any{"size": res.Size, "mime": res.MIME, "filename": res.Filename, "hash": res.Hash, "hash_ok": hashOK, "size_ok": sizeOK}
			if res.Size > 0 && hashOK && sizeOK && res.Hash != "" {
				r.OK, r.Status = true, "pass"
			} else {
				r.Status, r.Error = "fail", fmt.Sprintf("hash_ok=%v size_ok=%v size=%d", hashOK, sizeOK, res.Size)
			}
			add(r)
		}
	}
	if samples == 0 {
		add(liveResult{Name: "DownloadInboundMedia", Status: "blocked", Error: "no inbound media attachment captured; send an image/file/voice/video from QQ first", OK: false})
	}

	// 边界/错误契约（不依赖真实附件）
	// MediaID only -> ErrNotSupported
	{
		r := liveResult{Name: "DownloadInboundMedia(media_id_only)", Expected: "ErrNotSupported"}
		_, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{MediaID: "fake-media-id"})
		if errors.Is(err, transport.ErrNotSupported) {
			r.OK, r.Status, r.Detail = true, "pass", "ErrNotSupported"
		} else {
			r.Status, r.Error = "fail", fmt.Sprintf("want ErrNotSupported, got %v", err)
		}
		add(r)
	}
	// empty request -> ErrMediaInvalid
	{
		r := liveResult{Name: "DownloadInboundMedia(empty)", Expected: "ErrMediaInvalid"}
		_, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{})
		if errors.Is(err, transport.ErrMediaInvalid) {
			r.OK, r.Status, r.Detail = true, "pass", "ErrMediaInvalid"
		} else {
			r.Status, r.Error = "fail", fmt.Sprintf("want ErrMediaInvalid, got %v", err)
		}
		add(r)
	}
	// 有真实附件 URL 时验证 MaxBytes 与取消
	var firstURL string
	for u := range seenURL {
		firstURL = u
		break
	}
	if firstURL != "" {
		{
			r := liveResult{Name: "DownloadInboundMedia(max_bytes=1)", Expected: "ErrMediaTooLarge"}
			_, err := a.DownloadInboundMedia(ctx, transport.MediaDownloadRequest{URL: firstURL, MaxBytes: 1})
			if errors.Is(err, transport.ErrMediaTooLarge) {
				r.OK, r.Status, r.Detail = true, "pass", "ErrMediaTooLarge"
			} else {
				r.Status, r.Error = "fail", fmt.Sprintf("want ErrMediaTooLarge, got %v", err)
			}
			add(r)
		}
		{
			r := liveResult{Name: "DownloadInboundMedia(canceled)", Expected: "ErrMediaDownload wrapping context.Canceled"}
			cctx, cancel := context.WithCancel(ctx)
			cancel()
			_, err := a.DownloadInboundMedia(cctx, transport.MediaDownloadRequest{URL: firstURL})
			if errors.Is(err, transport.ErrMediaDownload) && errors.Is(err, context.Canceled) {
				r.OK, r.Status, r.Detail = true, "pass", "ErrMediaDownload + context.Canceled"
			} else {
				r.Status, r.Error = "fail", fmt.Sprintf("want ErrMediaDownload+context.Canceled, got %v", err)
			}
			add(r)
		}
	}
	// 非可信主机 URL：不得携带/获取 token（#902）
	{
		r := liveResult{Name: "DownloadInboundMedia(untrusted_url)", Expected: "ErrMediaInvalid"}
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		_, err := a.DownloadInboundMedia(callCtx, transport.MediaDownloadRequest{URL: "https://127.0.0.1:1/remilia-live-missing.png"})
		cancel()
		if errors.Is(err, transport.ErrMediaInvalid) {
			r.OK, r.Status, r.Detail = true, "pass", "ErrMediaInvalid"
		} else {
			r.Status, r.Error = "fail", fmt.Sprintf("want ErrMediaInvalid, got %v", err)
		}
		add(r)
	}
	liveRecordResult(dir, "media", out)
	return out
}

func liveSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
