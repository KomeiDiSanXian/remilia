package qq

// management.go 实现 QQ 官方群/用户管理可选接口。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	// maxGroupMemberPages 防止群列表/成员/公告/黑名单/入群申请等分页接口在
	// 服务端游标异常时无限翻页（#595、#830）。
	maxGroupMemberPages = maxMaterialPages
	// maxGroupMemberListMembers 是单次分页聚合结果的安全上限，防止单页超大
	// 或异常分页导致无界内存增长（#595、#830）。
	maxGroupMemberListMembers = 10000
	// maxGroupBlacklistBatch 是文档规定的单次黑名单操作上限。
	maxGroupBlacklistBatch = 20
	// maxGroupMuteDuration 是文档规定的单成员最大禁言时长。
	maxGroupMuteDuration = 30 * 24 * time.Hour
)

var (
	// ErrGroupListPageLimit 表示群列表分页超过安全页数上限。
	ErrGroupListPageLimit = errors.New("qq: group list page limit exceeded")
	// ErrGroupListCycle 表示群列表分页游标出现循环（含非相邻循环）。
	ErrGroupListCycle = errors.New("qq: group list cursor cycle")
	// ErrGroupListLimit 表示群列表聚合数量超过安全上限。
	ErrGroupListLimit = errors.New("qq: group list item limit exceeded")

	// 保留 #595 的导出错误名作为别名，既有调用方 errors.Is 继续生效。
	ErrGroupMemberListPageLimit = ErrGroupListPageLimit
	ErrGroupMemberListCycle     = ErrGroupListCycle
	ErrGroupMemberListLimit     = ErrGroupListLimit
)

func qqGroupPath(groupID, suffix string) string {
	return "/v2/groups/" + url.PathEscape(groupID) + suffix
}

// listQQGroupPages 按游标分页拉取群相关列表：#830。
// 游标经 url.QueryEscape 编码，限制页数与累计条数并检测循环/重复游标。
func (a *Adapter) listQQGroupPages(ctx context.Context, groupID, endpoint string, limit int, decode func([]byte) (next string, count int, err error)) error {
	cursor := ""
	seen := make(map[string]struct{})
	total := 0
	for page := 1; page <= maxGroupMemberPages; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cursor != "" {
			seen[cursor] = struct{}{}
		}
		query := "limit=" + strconv.Itoa(limit)
		if cursor != "" {
			query += "&cursor=" + url.QueryEscape(cursor)
		}
		raw, err := a.doJSON(ctx, http.MethodGet, qqGroupPath(groupID, endpoint)+"?"+query, map[string]any{})
		if err != nil {
			return err
		}
		next, count, err := decode(raw)
		if err != nil {
			return err
		}
		if total+count > maxGroupMemberListMembers {
			return fmt.Errorf("%w: exceeds %d items", ErrGroupListLimit, maxGroupMemberListMembers)
		}
		total += count
		if next == "" {
			return nil
		}
		if next == cursor {
			return fmt.Errorf("%w: cursor %q repeats immediately", ErrGroupListCycle, next)
		}
		if _, ok := seen[next]; ok {
			return fmt.Errorf("%w: cursor %q revisited", ErrGroupListCycle, next)
		}
		cursor = next
	}
	return fmt.Errorf("%w: exceeds %d pages", ErrGroupListPageLimit, maxGroupMemberPages)
}

// KickMember 实现 transport.GroupManager。
//
// 文档 batch_remove_members 仅接受 member_openids；permanent=true 时在移除
// 成功后额外调用 member_blacklist op=add（#830）。
func (a *Adapter) KickMember(ctx context.Context, groupID, userID string, permanent bool) error {
	_, err := a.doJSON(ctx, http.MethodPost, qqGroupPath(groupID, "/batch_remove_members"), map[string]any{
		"member_openids": []string{userID},
	})
	if err != nil {
		return err
	}
	if !permanent {
		return nil
	}
	failed, err := a.UpdateGroupBlacklist(ctx, groupID, []string{userID}, true)
	if err != nil {
		return err
	}
	if len(failed) > 0 {
		return fmt.Errorf("qq: add member to blacklist failed: %s", strings.Join(failed, ","))
	}
	return nil
}

// BanMember 实现 transport.GroupManager。
func (a *Adapter) BanMember(ctx context.Context, groupID, userID string, duration time.Duration) error {
	if duration > maxGroupMuteDuration {
		return fmt.Errorf("qq: mute duration %s exceeds 30 days", duration)
	}
	state := map[string]any{"member_openid": userID}
	if duration <= 0 {
		state["op"] = "del"
		state["mute_expire_at"] = ""
	} else {
		state["op"] = "add"
		state["mute_expire_at"] = a.timeNow().Add(duration).Format(time.RFC3339)
	}
	_, err := a.doJSON(ctx, http.MethodPost, qqGroupPath(groupID, "/restrict_chat_setting"), map[string]any{
		"members": []any{state},
	})
	return err
}

// SetAdmin 实现 transport.GroupManager（QQ 官方无此接口）。
func (a *Adapter) SetAdmin(context.Context, string, string, bool) error {
	return transport.ErrNotSupported
}

// DeleteMemberMessage 实现 transport.AutoModerator。
func (a *Adapter) DeleteMemberMessage(ctx context.Context, groupID, messageID string) error {
	_, err := a.doJSON(ctx, http.MethodDelete, qqGroupPath(groupID, "/messages/"+url.PathEscape(messageID)), map[string]any{})
	return err
}

// MuteAll 实现 transport.AutoModerator。
func (a *Adapter) MuteAll(context.Context, string, bool) error {
	return transport.ErrNotSupported
}

type qqGroupInfo struct {
	GroupOpenID    string   `json:"group_openid"`
	GroupName      string   `json:"group_name"`
	MemberNum      int      `json:"group_member_num"`
	FingerMemo     string   `json:"group_finger_memo"`
	UnionGroupID   string   `json:"union_group_openid"`
	ClassText      string   `json:"group_class_text"`
	Tags           []string `json:"group_tags"`
	OwnerOpenID    string   `json:"owner_openid"`
	OwnerUnionOpen string   `json:"owner_union_openid"`
}

// GetGroupInfo 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupInfo(ctx context.Context, groupID string) (transport.GroupInfo, error) {
	raw, err := a.doJSON(ctx, http.MethodGet, qqGroupPath(groupID, "/info"), map[string]any{})
	if err != nil {
		return transport.GroupInfo{}, err
	}
	var out qqGroupInfo
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GroupInfo{}, err
	}
	return transport.GroupInfo{
		ID:           out.GroupOpenID,
		Name:         out.GroupName,
		MemberCount:  out.MemberNum,
		Description:  out.FingerMemo,
		UnionID:      out.UnionGroupID,
		OwnerID:      out.OwnerOpenID,
		OwnerUnionID: out.OwnerUnionOpen,
		Category:     out.ClassText,
		Tags:         out.Tags,
	}, nil
}

// GetGroupBotState 实现 transport.GroupBotStateProvider（#830）。
func (a *Adapter) GetGroupBotState(ctx context.Context, groupID string) (transport.GroupBotState, error) {
	raw, err := a.doJSON(ctx, http.MethodGet, qqGroupPath(groupID, "/bot_state"), map[string]any{})
	if err != nil {
		return transport.GroupBotState{}, err
	}
	var out struct {
		MemberOpenID      string `json:"member_openid"`
		JoinedAt          string `json:"joined_at"`
		AllowProactiveMsg bool   `json:"allow_proactive_msg"`
		RecvMsgSetting    string `json:"recv_msg_setting"`
		MemberRole        string `json:"member_role"`
		AdminPermissions  []struct {
			Permission      string `json:"permission"`
			GroupAuthorized bool   `json:"group_authorized"`
		} `json:"admin_permissions"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GroupBotState{}, err
	}
	state := transport.GroupBotState{
		MemberID:          out.MemberOpenID,
		AllowProactiveMsg: out.AllowProactiveMsg,
		RecvMsgSetting:    out.RecvMsgSetting,
		Role:              qqRole(out.MemberRole),
	}
	if out.JoinedAt != "" {
		if ts, err := time.Parse(time.RFC3339, out.JoinedAt); err == nil {
			state.JoinedAt = ts
		}
	}
	for _, p := range out.AdminPermissions {
		state.AdminPermissions = append(state.AdminPermissions, transport.GroupBotPermission{
			Permission:      p.Permission,
			GroupAuthorized: p.GroupAuthorized,
		})
	}
	return state, nil
}

// ListGroupAnnouncements 实现 transport.GroupAnnouncementProvider（#830）。
func (a *Adapter) ListGroupAnnouncements(ctx context.Context, groupID string) ([]transport.GroupAnnouncement, error) {
	var out []transport.GroupAnnouncement
	err := a.listQQGroupPages(ctx, groupID, "/announces", 50, func(raw []byte) (string, int, error) {
		var page struct {
			Announces []struct {
				Content       string   `json:"content"`
				PublishTime   string   `json:"publish_time"`
				Pinned        bool     `json:"pinned"`
				PublisherID   string   `json:"publisher_openid"`
				PublisherName string   `json:"publisher_name"`
				ReadCount     int      `json:"read_count"`
				Images        []string `json:"images"`
				Type          string   `json:"type"`
			} `json:"announces"`
			NextCursor string `json:"next_cursor"`
		}
		if err := jsonx.Unmarshal(raw, &page); err != nil {
			return "", 0, err
		}
		for _, item := range page.Announces {
			ann := transport.GroupAnnouncement{
				Content:       item.Content,
				Pinned:        item.Pinned,
				PublisherID:   item.PublisherID,
				PublisherName: item.PublisherName,
				ReadCount:     item.ReadCount,
				Images:        item.Images,
				Type:          item.Type,
			}
			if item.PublishTime != "" {
				if ts, err := time.Parse(time.RFC3339, item.PublishTime); err == nil {
					ann.PublishTime = ts
				}
			}
			out = append(out, ann)
		}
		return page.NextCursor, len(page.Announces), nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListGroupBlacklist 实现 transport.GroupBlacklistManager（#830）。
func (a *Adapter) ListGroupBlacklist(ctx context.Context, groupID string) ([]transport.GroupBlacklistEntry, error) {
	var out []transport.GroupBlacklistEntry
	err := a.listQQGroupPages(ctx, groupID, "/member_blacklist", 100, func(raw []byte) (string, int, error) {
		var page struct {
			Users []struct {
				UnionOpenID  string `json:"union_openid"`
				MemberOpenID string `json:"member_openid"`
				Username     string `json:"username"`
				BannedAt     string `json:"banned_at"`
				Bot          bool   `json:"bot"`
			} `json:"users"`
			NextCursor string `json:"next_cursor"`
		}
		if err := jsonx.Unmarshal(raw, &page); err != nil {
			return "", 0, err
		}
		for _, user := range page.Users {
			entry := transport.GroupBlacklistEntry{
				UserID:      user.MemberOpenID,
				UnionID:     user.UnionOpenID,
				DisplayName: user.Username,
				IsBot:       user.Bot,
			}
			if user.BannedAt != "" {
				if ts, err := time.Parse(time.RFC3339, user.BannedAt); err == nil {
					entry.BannedAt = ts
				}
			}
			out = append(out, entry)
		}
		return page.NextCursor, len(page.Users), nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateGroupBlacklist 实现 transport.GroupBlacklistManager（#830）。
func (a *Adapter) UpdateGroupBlacklist(ctx context.Context, groupID string, userIDs []string, add bool) ([]string, error) {
	if len(userIDs) == 0 {
		return nil, errors.New("qq: blacklist operation requires at least one member")
	}
	if len(userIDs) > maxGroupBlacklistBatch {
		return nil, fmt.Errorf("qq: blacklist operation supports at most %d members per request", maxGroupBlacklistBatch)
	}
	op := "del"
	if add {
		op = "add"
	}
	raw, err := a.doJSON(ctx, http.MethodPost, qqGroupPath(groupID, "/member_blacklist"), map[string]any{
		"op":             op,
		"member_openids": append([]string(nil), userIDs...),
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		FailOpenIDs []string `json:"fail_openids"`
	}
	if len(raw) > 0 {
		if err := jsonx.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return out.FailOpenIDs, nil
}

// GetGroupMuteState 实现 transport.GroupMuteStateProvider（#830）。
func (a *Adapter) GetGroupMuteState(ctx context.Context, groupID string) (transport.GroupMuteState, error) {
	raw, err := a.doJSON(ctx, http.MethodGet, qqGroupPath(groupID, "/restrict_chat_setting"), map[string]any{})
	if err != nil {
		return transport.GroupMuteState{}, err
	}
	var out struct {
		GlobalRule struct {
			Mode          string `json:"mode"`
			ScheduleRules []struct {
				TaskID  string `json:"task_id"`
				StartAt string `json:"start_at"`
				EndAt   string `json:"end_at"`
				Enabled bool   `json:"enabled"`
			} `json:"schedule_rules"`
			RecurringRules []struct {
				TaskID    string `json:"task_id"`
				Weekdays  []int  `json:"weekdays"`
				StartTime string `json:"start_time"`
				EndTime   string `json:"end_time"`
				Enabled   bool   `json:"enabled"`
			} `json:"recurring_rules"`
		} `json:"global_rule"`
		Members []struct {
			MemberOpenID string `json:"member_openid"`
			MuteExpireAt string `json:"mute_expire_at"`
			Username     string `json:"username"`
			UnionOpenID  string `json:"union_openid"`
		} `json:"members"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GroupMuteState{}, err
	}
	state := transport.GroupMuteState{
		GlobalRule: transport.GroupGlobalMuteRule{Mode: out.GlobalRule.Mode},
	}
	for _, rule := range out.GlobalRule.ScheduleRules {
		item := transport.GroupMuteScheduleRule{TaskID: rule.TaskID, Enabled: rule.Enabled}
		if ts, err := time.Parse(time.RFC3339, rule.StartAt); err == nil {
			item.StartAt = ts
		}
		if ts, err := time.Parse(time.RFC3339, rule.EndAt); err == nil {
			item.EndAt = ts
		}
		state.GlobalRule.ScheduleRules = append(state.GlobalRule.ScheduleRules, item)
	}
	for _, rule := range out.GlobalRule.RecurringRules {
		state.GlobalRule.RecurringRules = append(state.GlobalRule.RecurringRules, transport.GroupMuteRecurringRule{
			TaskID:    rule.TaskID,
			Weekdays:  append([]int(nil), rule.Weekdays...),
			StartTime: rule.StartTime,
			EndTime:   rule.EndTime,
			Enabled:   rule.Enabled,
		})
	}
	for _, m := range out.Members {
		member := transport.GroupMemberMuteState{
			UserID:      m.MemberOpenID,
			DisplayName: m.Username,
			UnionID:     m.UnionOpenID,
		}
		if m.MuteExpireAt != "" {
			if ts, err := time.Parse(time.RFC3339, m.MuteExpireAt); err == nil {
				member.MuteExpireAt = ts
			}
		}
		state.Members = append(state.Members, member)
	}
	return state, nil
}

// ListGroupJoinRequests 实现 transport.GroupJoinRequestManager（#830）。
func (a *Adapter) ListGroupJoinRequests(ctx context.Context, groupID string) ([]transport.GroupJoinRequest, error) {
	var out []transport.GroupJoinRequest
	err := a.listQQGroupPages(ctx, groupID, "/join_request_list", 50, func(raw []byte) (string, int, error) {
		var page struct {
			List []struct {
				JoinRequestID string `json:"join_request_id"`
				RiskTips      string `json:"risk_tips"`
				UnionOpenID   string `json:"union_openid"`
				MemberOpenID  string `json:"member_openid"`
				Username      string `json:"username"`
				ApplyAt       string `json:"apply_at"`
				ApplySource   string `json:"apply_source"`
				InvitedBy     string `json:"invited_by"`
				Bot           bool   `json:"bot"`
				VerifyInfo    struct {
					Method        string `json:"method"`
					VerifyMessage string `json:"verify_message"`
					ReviewQAList  []struct {
						Question string `json:"question"`
						Answer   string `json:"answer"`
					} `json:"review_qa_list"`
				} `json:"verify_info"`
				AutoApproved struct {
					StrategyID string `json:"strategy_id"`
				} `json:"auto_approved"`
			} `json:"list"`
			NextCursor string `json:"next_cursor"`
		}
		if err := jsonx.Unmarshal(raw, &page); err != nil {
			return "", 0, err
		}
		for _, item := range page.List {
			req := transport.GroupJoinRequest{
				ID:                     item.JoinRequestID,
				UserID:                 item.MemberOpenID,
				UnionID:                item.UnionOpenID,
				DisplayName:            item.Username,
				RiskTips:               item.RiskTips,
				ApplySource:            item.ApplySource,
				InvitedBy:              item.InvitedBy,
				IsBot:                  item.Bot,
				AutoApprovedStrategyID: item.AutoApproved.StrategyID,
				VerifyInfo: transport.GroupJoinRequestVerifyInfo{
					Method:        item.VerifyInfo.Method,
					VerifyMessage: item.VerifyInfo.VerifyMessage,
				},
			}
			if item.ApplyAt != "" {
				if ts, err := time.Parse(time.RFC3339, item.ApplyAt); err == nil {
					req.ApplyAt = ts
				}
			}
			for _, qa := range item.VerifyInfo.ReviewQAList {
				req.VerifyInfo.ReviewQA = append(req.VerifyInfo.ReviewQA, transport.GroupJoinRequestReviewQA{
					Question: qa.Question,
					Answer:   qa.Answer,
				})
			}
			out = append(out, req)
		}
		return page.NextCursor, len(page.List), nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DecideGroupJoinRequest 实现 transport.GroupJoinRequestManager（#830）。
func (a *Adapter) DecideGroupJoinRequest(ctx context.Context, groupID, memberID string, decision transport.GroupJoinDecision) error {
	if strings.TrimSpace(memberID) == "" {
		return errors.New("qq: join request member id is required")
	}
	body := map[string]any{"op": "decline"}
	if decision.Approve {
		body["op"] = "approve"
	}
	if decision.RequestID != "" {
		body["join_request_id"] = decision.RequestID
	}
	if !decision.Approve {
		if decision.RejectReason != "" {
			body["reject_reason"] = decision.RejectReason
		}
		if decision.AddToBlacklist {
			body["add_to_member_blacklist"] = true
		}
	}
	_, err := a.doJSON(ctx, http.MethodPost, qqGroupPath(groupID, "/approval_join_request/"+url.PathEscape(memberID)), body)
	return err
}

type qqMember struct {
	MemberOpenID string `json:"member_openid"`
	Username     string `json:"username"`
	MemberRole   string `json:"member_role"`
	Avatar       string `json:"avatar"`
	UnionOpenID  string `json:"union_openid"`
	JoinedAt     string `json:"joined_at"`
}

func (m qqMember) info() transport.GroupMemberInfo {
	info := transport.GroupMemberInfo{
		UserID:      m.MemberOpenID,
		DisplayName: m.Username,
		Role:        qqRole(m.MemberRole),
		AvatarURL:   m.Avatar,
		UnionID:     m.UnionOpenID,
	}
	if m.JoinedAt != "" {
		if t, err := time.Parse(time.RFC3339, m.JoinedAt); err == nil {
			info.JoinedAt = t
		}
	}
	return info
}

func qqRole(raw string) event.GroupRole {
	switch raw {
	case "owner":
		return event.GroupRoleOwner
	case "admin":
		return event.GroupRoleAdmin
	case "member":
		return event.GroupRoleMember
	default:
		return event.GroupRoleUnknown
	}
}

// GetGroupMemberList 实现 transport.GroupInfoProvider（cursor 分页）。
//
// 游标作为不透明值经 url.QueryEscape 编码后放入查询串，保留 + / = & 等
// 字符原值（#595）。分页最多 maxGroupMemberPages 页、聚合最多
// maxGroupMemberListMembers 名成员；检测所有已访问游标（包括 A→B→A 这类
// 非相邻循环），超限或循环返回 typed error，避免卡死或无界内存增长。
func (a *Adapter) GetGroupMemberList(ctx context.Context, groupID string) ([]transport.GroupMemberInfo, error) {
	var list []transport.GroupMemberInfo
	cursor := ""
	seen := make(map[string]struct{})
	for page := 1; page <= maxGroupMemberPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cursor != "" {
			seen[cursor] = struct{}{}
		}
		path := qqGroupPath(groupID, "/members")
		if cursor != "" {
			path += "?cursor=" + url.QueryEscape(cursor)
		}
		raw, err := a.doJSON(ctx, http.MethodGet, path, map[string]any{})
		if err != nil {
			return nil, err
		}
		var out struct {
			Members    []qqMember `json:"members"`
			NextCursor string     `json:"next_cursor"`
		}
		if err := jsonx.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		if len(list)+len(out.Members) > maxGroupMemberListMembers {
			return nil, fmt.Errorf("%w: exceeds %d members", ErrGroupMemberListLimit, maxGroupMemberListMembers)
		}
		for _, m := range out.Members {
			list = append(list, m.info())
		}
		if out.NextCursor == "" {
			return list, nil
		}
		if out.NextCursor == cursor {
			return nil, fmt.Errorf("%w: cursor %q repeats immediately", ErrGroupMemberListCycle, out.NextCursor)
		}
		if _, ok := seen[out.NextCursor]; ok {
			return nil, fmt.Errorf("%w: cursor %q revisited", ErrGroupMemberListCycle, out.NextCursor)
		}
		cursor = out.NextCursor
	}
	return nil, fmt.Errorf("%w: exceeds %d pages", ErrGroupMemberListPageLimit, maxGroupMemberPages)
}

// GetGroupMember 实现 transport.GroupInfoProvider。
func (a *Adapter) GetGroupMember(ctx context.Context, groupID, userID string) (transport.GroupMemberInfo, error) {
	raw, err := a.doJSON(ctx, http.MethodGet, qqGroupPath(groupID, "/members/"+url.PathEscape(userID)), map[string]any{})
	if err != nil {
		return transport.GroupMemberInfo{}, err
	}
	var out qqMember
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.GroupMemberInfo{}, err
	}
	return out.info(), nil
}

// GetJoinedGroups 实现 transport.GroupInfoProvider（QQ 无此接口）。
func (a *Adapter) GetJoinedGroups(context.Context) ([]transport.GroupInfo, error) {
	return nil, transport.ErrNotSupported
}

// GetUserInfo 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserInfo(ctx context.Context, userID string) (transport.UserProfile, error) {
	raw, err := a.doJSON(ctx, http.MethodGet, "/v2/users/"+url.PathEscape(userID)+"/info", map[string]any{})
	if err != nil {
		return transport.UserProfile{}, err
	}
	var out struct {
		Username          string `json:"username"`
		Avatar            string `json:"avatar"`
		UnionOpenID       string `json:"union_openid"`
		AllowProactiveMsg bool   `json:"allow_proactive_msg"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return transport.UserProfile{}, err
	}
	return transport.UserProfile{ID: userID, DisplayName: out.Username, AvatarURL: out.Avatar, UnionID: out.UnionOpenID, AllowProactiveMsg: out.AllowProactiveMsg}, nil
}

// GetUserAvatarURL 实现 transport.UserInfoProvider。
func (a *Adapter) GetUserAvatarURL(ctx context.Context, userID string) (string, error) {
	p, err := a.GetUserInfo(ctx, userID)
	if err != nil {
		return "", err
	}
	if p.AvatarURL == "" {
		return "", errors.New("qq: user has no avatar")
	}
	return p.AvatarURL, nil
}

// Join approval strategy management（#841）。

const (
	maxJoinApprovalGroups        = 100
	maxJoinApprovalWhitelist     = 10000
	joinApprovalStrategyEndpoint = "/v2/groups/join_approval_strategy"
)

type qqJoinApprovalStrategy struct {
	StrategyID         string   `json:"strategy_id"`
	GroupOpenIDs       []string `json:"group_openids"`
	GroupIDs           []string `json:"group_ids"`
	WhitelistUserCount int      `json:"whitelist_user_count"`
	IsEnable           string   `json:"is_enable"`
	ExpireAt           string   `json:"expire_at"`
	CreatedAt          string   `json:"created_at"`
	UpdatedAt          string   `json:"updated_at"`
	Remark             string   `json:"remark"`
}

func qqParseOptionalTime(raw string) time.Time {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts
	}
	return time.Time{}
}

func (s qqJoinApprovalStrategy) transport() transport.JoinApprovalStrategy {
	return transport.JoinApprovalStrategy{
		ID:                 s.StrategyID,
		GroupOpenIDs:       append([]string(nil), s.GroupOpenIDs...),
		GroupIDs:           append([]string(nil), s.GroupIDs...),
		WhitelistUserCount: s.WhitelistUserCount,
		Enabled:            s.IsEnable == "on",
		ExpireAt:           qqParseOptionalTime(s.ExpireAt),
		CreatedAt:          qqParseOptionalTime(s.CreatedAt),
		UpdatedAt:          qqParseOptionalTime(s.UpdatedAt),
		Remark:             s.Remark,
	}
}

func validateJoinApprovalGroups(openIDs, groupIDs []string) error {
	if (len(openIDs) == 0) == (len(groupIDs) == 0) {
		return errors.New("qq: group_openids and group_ids must be mutually exclusive and one is required")
	}
	if len(openIDs) > maxJoinApprovalGroups || len(groupIDs) > maxJoinApprovalGroups {
		return fmt.Errorf("qq: join approval strategy group list exceeds %d", maxJoinApprovalGroups)
	}
	return nil
}

// ListJoinApprovalStrategies 实现 transport.JoinApprovalStrategyManager（#841）。
func (a *Adapter) ListJoinApprovalStrategies(ctx context.Context) ([]transport.JoinApprovalStrategy, error) {
	var out []transport.JoinApprovalStrategy
	cursor := ""
	seen := make(map[string]struct{})
	total := 0
	for page := 1; page <= maxGroupMemberPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cursor != "" {
			seen[cursor] = struct{}{}
		}
		path := joinApprovalStrategyEndpoint + "?limit=50"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		raw, err := a.doJSON(ctx, http.MethodGet, path, map[string]any{})
		if err != nil {
			return nil, err
		}
		var result struct {
			Strategies []qqJoinApprovalStrategy `json:"strategies"`
			NextCursor string                   `json:"next_cursor"`
		}
		if err := jsonx.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		if total+len(result.Strategies) > maxGroupMemberListMembers {
			return nil, fmt.Errorf("%w: exceeds %d join approval strategies", ErrGroupListLimit, maxGroupMemberListMembers)
		}
		total += len(result.Strategies)
		for _, item := range result.Strategies {
			out = append(out, item.transport())
		}
		if result.NextCursor == "" {
			return out, nil
		}
		if result.NextCursor == cursor {
			return nil, fmt.Errorf("%w: cursor %q repeats immediately", ErrGroupListCycle, result.NextCursor)
		}
		if _, ok := seen[result.NextCursor]; ok {
			return nil, fmt.Errorf("%w: cursor %q revisited", ErrGroupListCycle, result.NextCursor)
		}
		cursor = result.NextCursor
	}
	return nil, fmt.Errorf("%w: exceeds %d pages", ErrGroupListPageLimit, maxGroupMemberPages)
}

// CreateJoinApprovalStrategy 实现 transport.JoinApprovalStrategyManager（#841）。
func (a *Adapter) CreateJoinApprovalStrategy(ctx context.Context, input transport.JoinApprovalStrategyCreate) (transport.JoinApprovalStrategy, error) {
	if err := validateJoinApprovalGroups(input.GroupOpenIDs, input.GroupIDs); err != nil {
		return transport.JoinApprovalStrategy{}, err
	}
	body := map[string]any{}
	if len(input.GroupOpenIDs) > 0 {
		body["group_openids"] = append([]string(nil), input.GroupOpenIDs...)
	} else {
		body["group_ids"] = append([]string(nil), input.GroupIDs...)
	}
	if input.Enabled != nil {
		body["is_enable"] = "off"
		if *input.Enabled {
			body["is_enable"] = "on"
		}
	}
	if input.ExpireAt != nil && !input.ExpireAt.IsZero() {
		body["expire_at"] = input.ExpireAt.Format(time.RFC3339)
	}
	if input.Remark != "" {
		body["remark"] = input.Remark
	}
	raw, err := a.doJSON(ctx, http.MethodPost, joinApprovalStrategyEndpoint, body)
	if err != nil {
		return transport.JoinApprovalStrategy{}, err
	}
	var result struct {
		StrategyID string `json:"strategy_id"`
		IsEnable   string `json:"is_enable"`
		ExpireAt   string `json:"expire_at"`
	}
	if err := jsonx.Unmarshal(raw, &result); err != nil {
		return transport.JoinApprovalStrategy{}, err
	}
	if result.StrategyID == "" {
		return transport.JoinApprovalStrategy{}, errors.New("qq: create join approval strategy returned no strategy_id")
	}
	out := transport.JoinApprovalStrategy{
		ID:           result.StrategyID,
		GroupOpenIDs: append([]string(nil), input.GroupOpenIDs...),
		GroupIDs:     append([]string(nil), input.GroupIDs...),
		Enabled:      result.IsEnable == "on",
		ExpireAt:     qqParseOptionalTime(result.ExpireAt),
		Remark:       input.Remark,
	}
	if result.IsEnable == "" && input.Enabled != nil {
		out.Enabled = *input.Enabled
	}
	return out, nil
}

// UpdateJoinApprovalStrategy 实现 transport.JoinApprovalStrategyManager（#841）。
func (a *Adapter) UpdateJoinApprovalStrategy(ctx context.Context, strategyID string, patch transport.JoinApprovalStrategyPatch) (transport.JoinApprovalStrategy, error) {
	if strings.TrimSpace(strategyID) == "" {
		return transport.JoinApprovalStrategy{}, errors.New("qq: join approval strategy id is required")
	}
	if patch.Enabled == nil && patch.ExpireAt == nil && patch.GroupAction == nil && patch.Remark == nil {
		return transport.JoinApprovalStrategy{}, errors.New("qq: join approval strategy patch is empty")
	}
	body := map[string]any{}
	if patch.Enabled != nil {
		body["is_enable"] = "off"
		if *patch.Enabled {
			body["is_enable"] = "on"
		}
	}
	if patch.ExpireAt != nil {
		if patch.ExpireAt.IsZero() {
			body["expire_at"] = ""
		} else {
			body["expire_at"] = patch.ExpireAt.Format(time.RFC3339)
		}
	}
	if patch.Remark != nil {
		body["remark"] = *patch.Remark
	}
	if patch.GroupAction != nil {
		if err := validateJoinApprovalGroups(patch.GroupAction.GroupOpenIDs, patch.GroupAction.GroupIDs); err != nil {
			return transport.JoinApprovalStrategy{}, err
		}
		action := map[string]any{"op": "del"}
		if patch.GroupAction.Add {
			action["op"] = "add"
		}
		if len(patch.GroupAction.GroupOpenIDs) > 0 {
			action["group_openids"] = append([]string(nil), patch.GroupAction.GroupOpenIDs...)
		} else {
			action["group_ids"] = append([]string(nil), patch.GroupAction.GroupIDs...)
		}
		body["group_action"] = action
	}
	raw, err := a.doJSON(ctx, http.MethodPatch, joinApprovalStrategyEndpoint+"/"+url.PathEscape(strategyID), body)
	if err != nil {
		return transport.JoinApprovalStrategy{}, err
	}
	var result struct {
		IsEnable string `json:"is_enable"`
		ExpireAt string `json:"expire_at"`
	}
	if err := jsonx.Unmarshal(raw, &result); err != nil {
		return transport.JoinApprovalStrategy{}, err
	}
	out := transport.JoinApprovalStrategy{
		ID:       strategyID,
		Enabled:  result.IsEnable == "on",
		ExpireAt: qqParseOptionalTime(result.ExpireAt),
	}
	if result.IsEnable == "" && patch.Enabled != nil {
		out.Enabled = *patch.Enabled
	}
	if result.ExpireAt == "" && patch.ExpireAt != nil {
		out.ExpireAt = *patch.ExpireAt
	}
	if patch.Remark != nil {
		out.Remark = *patch.Remark
	}
	return out, nil
}

// DeleteJoinApprovalStrategy 实现 transport.JoinApprovalStrategyManager（#841）。
func (a *Adapter) DeleteJoinApprovalStrategy(ctx context.Context, strategyID string) error {
	if strings.TrimSpace(strategyID) == "" {
		return errors.New("qq: join approval strategy id is required")
	}
	_, err := a.doJSON(ctx, http.MethodDelete, joinApprovalStrategyEndpoint+"/"+url.PathEscape(strategyID), map[string]any{})
	return err
}

// ExecuteJoinApprovalStrategy 实现 transport.JoinApprovalStrategyManager（#841）。
func (a *Adapter) ExecuteJoinApprovalStrategy(ctx context.Context, strategyID string) error {
	if strings.TrimSpace(strategyID) == "" {
		return errors.New("qq: join approval strategy id is required")
	}
	_, err := a.doJSON(ctx, http.MethodPost, joinApprovalStrategyEndpoint+"/"+url.PathEscape(strategyID)+"/execute", map[string]any{})
	return err
}

// UpdateJoinApprovalWhitelist 实现 transport.JoinApprovalStrategyManager（#841）。
func (a *Adapter) UpdateJoinApprovalWhitelist(ctx context.Context, strategyID string, users []string, add bool) (transport.JoinApprovalWhitelistResult, error) {
	if strings.TrimSpace(strategyID) == "" {
		return transport.JoinApprovalWhitelistResult{}, errors.New("qq: join approval strategy id is required")
	}
	if len(users) == 0 {
		return transport.JoinApprovalWhitelistResult{}, errors.New("qq: join approval whitelist requires at least one user")
	}
	if len(users) > maxJoinApprovalWhitelist {
		return transport.JoinApprovalWhitelistResult{}, fmt.Errorf("qq: join approval whitelist exceeds %d users per request", maxJoinApprovalWhitelist)
	}
	op := "del"
	if add {
		op = "add"
	}
	raw, err := a.doJSON(ctx, http.MethodPost, joinApprovalStrategyEndpoint+"/"+url.PathEscape(strategyID)+"/whitelist_users", map[string]any{
		"op":              op,
		"whitelist_users": append([]string(nil), users...),
	})
	if err != nil {
		return transport.JoinApprovalWhitelistResult{}, err
	}
	var result struct {
		StrategyID         string `json:"strategy_id"`
		WhitelistUserCount int    `json:"whitelist_user_count"`
		UpdatedAt          string `json:"updated_at"`
	}
	if err := jsonx.Unmarshal(raw, &result); err != nil {
		return transport.JoinApprovalWhitelistResult{}, err
	}
	return transport.JoinApprovalWhitelistResult{
		StrategyID:         result.StrategyID,
		WhitelistUserCount: result.WhitelistUserCount,
		UpdatedAt:          qqParseOptionalTime(result.UpdatedAt),
	}, nil
}

var (
	_ transport.GroupManager                = (*Adapter)(nil)
	_ transport.AutoModerator               = (*Adapter)(nil)
	_ transport.GroupInfoProvider           = (*Adapter)(nil)
	_ transport.UserInfoProvider            = (*Adapter)(nil)
	_ transport.GroupBotStateProvider       = (*Adapter)(nil)
	_ transport.GroupAnnouncementProvider   = (*Adapter)(nil)
	_ transport.GroupBlacklistManager       = (*Adapter)(nil)
	_ transport.GroupMuteStateProvider      = (*Adapter)(nil)
	_ transport.GroupJoinRequestManager     = (*Adapter)(nil)
	_ transport.JoinApprovalStrategyManager = (*Adapter)(nil)
)
