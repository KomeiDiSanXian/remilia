package qq

// menu_panel.go 实现 QQ 官方全局自定义菜单与指令面板管理（#843）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

const (
	maxBotMenuItems       = 10
	maxBotSubMenuItems    = 5
	maxPanelItems         = 20
	maxPanelTargets       = 20
	maxPanelListPages     = maxGroupMemberPages
	maxPanelListRecords   = maxGroupMemberListMembers
	botMenuEndpoint       = "/v2/menu"
	commandPanelsEndpoint = "/v2/panels"
)

func qqParsePanelTime(raw string) time.Time {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts
	}
	return time.Time{}
}

func validPanelScope(scope string) bool {
	switch scope {
	case "c2c", "group", "channel", "dm":
		return true
	default:
		return false
	}
}

func validateBotMenu(menu transport.BotMenu) error {
	if len(menu.Items) > maxBotMenuItems {
		return fmt.Errorf("qq: bot menu supports at most %d items", maxBotMenuItems)
	}
	for i, item := range menu.Items {
		if strings.TrimSpace(item.Name) == "" {
			return fmt.Errorf("qq: bot menu item[%d] name is required", i)
		}
		switch item.Type {
		case "switch", "send_message", "link", "menu":
		default:
			return fmt.Errorf("qq: bot menu item[%d] has unsupported type %q", i, item.Type)
		}
		if item.Type == "link" && !strings.HasPrefix(item.Link, "https://") {
			return fmt.Errorf("qq: bot menu item[%d] link must start with https://", i)
		}
		if item.Type == "switch" && item.Switch == nil {
			return fmt.Errorf("qq: bot menu item[%d] switch config is required", i)
		}
		if item.Type != "menu" && len(item.SubMenuItems) > 0 {
			return fmt.Errorf("qq: bot menu item[%d] sub_menu_items only valid for type=menu", i)
		}
		if item.Type == "menu" {
			if len(item.SubMenuItems) == 0 || len(item.SubMenuItems) > maxBotSubMenuItems {
				return fmt.Errorf("qq: bot menu item[%d] requires 1..%d sub_menu_items", i, maxBotSubMenuItems)
			}
			for j, sub := range item.SubMenuItems {
				if strings.TrimSpace(sub.Name) == "" {
					return fmt.Errorf("qq: bot sub menu item[%d][%d] name is required", i, j)
				}
				switch sub.Type {
				case "send_message", "link":
				default:
					return fmt.Errorf("qq: bot sub menu item[%d][%d] has unsupported type %q", i, j, sub.Type)
				}
				if sub.Type == "link" && !strings.HasPrefix(sub.Link, "https://") {
					return fmt.Errorf("qq: bot sub menu item[%d][%d] link must start with https://", i, j)
				}
			}
		}
	}
	return nil
}

func validateCommandPanel(panel transport.CommandPanel) error {
	if len(panel.Items) > maxPanelItems {
		return fmt.Errorf("qq: command panel supports at most %d items", maxPanelItems)
	}
	for i, item := range panel.Items {
		switch item.Type {
		case "command", "link":
		default:
			return fmt.Errorf("qq: command panel item[%d] has unsupported type %q", i, item.Type)
		}
		if item.Type == "link" && !strings.HasPrefix(item.Link, "https://") {
			return fmt.Errorf("qq: command panel item[%d] link must start with https://", i)
		}
	}
	return nil
}

func normalizePanelTarget(scope, targetType string) (string, error) {
	if !validPanelScope(scope) {
		return "", fmt.Errorf("qq: unsupported command panel scope %q", scope)
	}
	if targetType == "" {
		targetType = "all"
	}
	switch targetType {
	case "all", "specific":
	default:
		return "", fmt.Errorf("qq: unsupported command panel target_type %q", targetType)
	}
	if (scope == "channel" || scope == "dm") && targetType != "all" {
		return "", fmt.Errorf("qq: scope %s only supports target_type=all", scope)
	}
	if targetType == "specific" && scope != "c2c" && scope != "group" {
		return "", fmt.Errorf("qq: scope %s does not support target_type=specific", scope)
	}
	return targetType, nil
}

// GetBotMenu 实现 transport.BotMenuManager（#843）。
func (a *Adapter) GetBotMenu(ctx context.Context) (transport.BotMenuState, error) {
	raw, err := a.doJSON(ctx, http.MethodGet, botMenuEndpoint, map[string]any{})
	if err != nil {
		return transport.BotMenuState{}, err
	}
	var out struct {
		Version int                `json:"version"`
		Menu    *transport.BotMenu `json:"menu"`
	}
	if len(raw) > 0 {
		if err := jsonx.Unmarshal(raw, &out); err != nil {
			return transport.BotMenuState{}, err
		}
	}
	return transport.BotMenuState{Version: out.Version, Menu: out.Menu}, nil
}

// SetBotMenu 实现 transport.BotMenuManager（#843）。
func (a *Adapter) SetBotMenu(ctx context.Context, menu transport.BotMenu) (int, error) {
	if err := validateBotMenu(menu); err != nil {
		return 0, err
	}
	raw, err := a.doJSON(ctx, http.MethodPut, botMenuEndpoint, map[string]any{"menu": menu})
	if err != nil {
		return 0, err
	}
	var out struct {
		Version int `json:"version"`
	}
	if len(raw) > 0 {
		if err := jsonx.Unmarshal(raw, &out); err != nil {
			return 0, err
		}
	}
	return out.Version, nil
}

type qqCommandPanelRecord struct {
	PanelID      string                 `json:"panel_id"`
	Scope        string                 `json:"scope"`
	TargetType   string                 `json:"target_type"`
	Panel        transport.CommandPanel `json:"panel"`
	CreatedAt    string                 `json:"created_at"`
	UpdatedAt    string                 `json:"updated_at"`
	Version      int                    `json:"version"`
	UserOpenIDs  []string               `json:"user_openids"`
	GroupOpenIDs []string               `json:"group_openids"`
}

func (r qqCommandPanelRecord) transport() transport.CommandPanelRecord {
	return transport.CommandPanelRecord{
		ID:           r.PanelID,
		Scope:        r.Scope,
		TargetType:   r.TargetType,
		Panel:        r.Panel,
		CreatedAt:    qqParsePanelTime(r.CreatedAt),
		UpdatedAt:    qqParsePanelTime(r.UpdatedAt),
		Version:      r.Version,
		UserOpenIDs:  append([]string(nil), r.UserOpenIDs...),
		GroupOpenIDs: append([]string(nil), r.GroupOpenIDs...),
	}
}

// ListCommandPanels 实现 transport.CommandPanelManager（#843）。
func (a *Adapter) ListCommandPanels(ctx context.Context, scope string) ([]transport.CommandPanelRecord, error) {
	if !validPanelScope(scope) {
		return nil, fmt.Errorf("qq: unsupported command panel scope %q", scope)
	}
	var out []transport.CommandPanelRecord
	cursor := ""
	seen := make(map[string]struct{})
	for page := 1; page <= maxPanelListPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cursor != "" {
			seen[cursor] = struct{}{}
		}
		path := commandPanelsEndpoint + "?scope=" + url.QueryEscape(scope) + "&limit=50"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		raw, err := a.doJSON(ctx, http.MethodGet, path, map[string]any{})
		if err != nil {
			return nil, err
		}
		var result struct {
			Records    []qqCommandPanelRecord `json:"records"`
			NextCursor string                 `json:"next_cursor"`
			IsEnd      bool                   `json:"is_end"`
		}
		if err := jsonx.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		if len(out)+len(result.Records) > maxPanelListRecords {
			return nil, fmt.Errorf("%w: exceeds %d command panels", ErrGroupListLimit, maxPanelListRecords)
		}
		for _, record := range result.Records {
			out = append(out, record.transport())
		}
		if result.IsEnd || result.NextCursor == "" {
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
	return nil, fmt.Errorf("%w: exceeds %d pages", ErrGroupListPageLimit, maxPanelListPages)
}

// CreateCommandPanel 实现 transport.CommandPanelManager（#843）。
func (a *Adapter) CreateCommandPanel(ctx context.Context, input transport.CommandPanelCreate) (string, error) {
	targetType, err := normalizePanelTarget(input.Scope, input.TargetType)
	if err != nil {
		return "", err
	}
	if err := validateCommandPanel(input.Panel); err != nil {
		return "", err
	}
	if len(input.UserOpenIDs) > maxPanelTargets || len(input.GroupOpenIDs) > maxPanelTargets {
		return "", fmt.Errorf("qq: command panel target list exceeds %d", maxPanelTargets)
	}
	if targetType == "all" && (len(input.UserOpenIDs) > 0 || len(input.GroupOpenIDs) > 0) {
		return "", errors.New("qq: target_type=all does not accept target openids")
	}
	if input.Scope == "c2c" && len(input.GroupOpenIDs) > 0 {
		return "", errors.New("qq: c2c command panel only accepts user_openids")
	}
	if input.Scope == "group" && len(input.UserOpenIDs) > 0 {
		return "", errors.New("qq: group command panel only accepts group_openids")
	}
	body := map[string]any{
		"scope":       input.Scope,
		"target_type": targetType,
		"panel":       input.Panel,
	}
	if len(input.UserOpenIDs) > 0 {
		body["user_openids"] = append([]string(nil), input.UserOpenIDs...)
	}
	if len(input.GroupOpenIDs) > 0 {
		body["group_openids"] = append([]string(nil), input.GroupOpenIDs...)
	}
	raw, err := a.doJSON(ctx, http.MethodPost, commandPanelsEndpoint, body)
	if err != nil {
		return "", err
	}
	var out struct {
		PanelID string `json:"panel_id"`
	}
	if err := jsonx.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.PanelID == "" {
		return "", errors.New("qq: create command panel returned no panel_id")
	}
	return out.PanelID, nil
}

// GetCommandPanel 实现 transport.CommandPanelManager（#843）。
func (a *Adapter) GetCommandPanel(ctx context.Context, panelID string) (transport.CommandPanelRecord, error) {
	if strings.TrimSpace(panelID) == "" {
		return transport.CommandPanelRecord{}, errors.New("qq: command panel id is required")
	}
	raw, err := a.doJSON(ctx, http.MethodGet, commandPanelsEndpoint+"/"+url.PathEscape(panelID), map[string]any{})
	if err != nil {
		return transport.CommandPanelRecord{}, err
	}
	var record qqCommandPanelRecord
	if err := jsonx.Unmarshal(raw, &record); err != nil {
		return transport.CommandPanelRecord{}, err
	}
	return record.transport(), nil
}

// UpdateCommandPanel 实现 transport.CommandPanelManager（#843）。
func (a *Adapter) UpdateCommandPanel(ctx context.Context, panelID string, panel transport.CommandPanel) (int, error) {
	if strings.TrimSpace(panelID) == "" {
		return 0, errors.New("qq: command panel id is required")
	}
	if err := validateCommandPanel(panel); err != nil {
		return 0, err
	}
	raw, err := a.doJSON(ctx, http.MethodPut, commandPanelsEndpoint+"/"+url.PathEscape(panelID), map[string]any{"panel": panel})
	if err != nil {
		return 0, err
	}
	var out struct {
		Version int `json:"version"`
	}
	if len(raw) > 0 {
		if err := jsonx.Unmarshal(raw, &out); err != nil {
			return 0, err
		}
	}
	return out.Version, nil
}

// DeleteCommandPanel 实现 transport.CommandPanelManager（#843）。
func (a *Adapter) DeleteCommandPanel(ctx context.Context, panelID string) error {
	if strings.TrimSpace(panelID) == "" {
		return errors.New("qq: command panel id is required")
	}
	_, err := a.doJSON(ctx, http.MethodDelete, commandPanelsEndpoint+"/"+url.PathEscape(panelID), map[string]any{})
	return err
}

// UpdateCommandPanelTargets 实现 transport.CommandPanelManager（#843）。
func (a *Adapter) UpdateCommandPanelTargets(ctx context.Context, panelID string, patch transport.CommandPanelTargetPatch) error {
	if strings.TrimSpace(panelID) == "" {
		return errors.New("qq: command panel id is required")
	}
	if (len(patch.UserOpenIDs) == 0) == (len(patch.GroupOpenIDs) == 0) {
		return errors.New("qq: command panel target patch requires exactly one of user_openids or group_openids")
	}
	if len(patch.UserOpenIDs) > maxPanelTargets || len(patch.GroupOpenIDs) > maxPanelTargets {
		return fmt.Errorf("qq: command panel target list exceeds %d", maxPanelTargets)
	}
	op := "del"
	if patch.Add {
		op = "add"
	}
	body := map[string]any{"op": op}
	if len(patch.UserOpenIDs) > 0 {
		body["user_openids"] = append([]string(nil), patch.UserOpenIDs...)
	} else {
		body["group_openids"] = append([]string(nil), patch.GroupOpenIDs...)
	}
	_, err := a.doJSON(ctx, http.MethodPut, commandPanelsEndpoint+"/"+url.PathEscape(panelID)+"/target", body)
	return err
}

var (
	_ transport.BotMenuManager      = (*Adapter)(nil)
	_ transport.CommandPanelManager = (*Adapter)(nil)
)
