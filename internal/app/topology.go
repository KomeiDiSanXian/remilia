package app

import (
	"fmt"
	"strings"

	"github.com/KomeiDiSanXian/remilia/v2/internal/configcheck"
)

// ListenerEndpoints 返回配置中实际会绑定监听的地址及其配置来源路径（#646）。
//
// 仅包含当前模式下会启动的监听：平台 webhook/reverse 适配器、启用的 webhook
// connector、admin.listen 以及独立 pprof listener。pprof.listen 与 admin.listen
// 完全相同时复用同一个 admin mux（cmd/remilia 的 pprofOnAdmin 语义），不视为冲突；
// 端口 0 由内核分配临时端口，由 configcheck 忽略冲突判定。
func (c *Config) ListenerEndpoints() []configcheck.Listener {
	var out []configcheck.Listener
	add := func(owner, address string) {
		if strings.TrimSpace(address) == "" {
			return
		}
		out = append(out, configcheck.Listener{Owner: owner, Address: address})
	}
	adminListen := strings.TrimSpace(c.Admin.Listen)
	if adminListen != "" {
		add("admin.listen", adminListen)
	}
	if c.Observability.PProf.Enabled {
		pprofListen := strings.TrimSpace(c.Observability.PProf.Listen)
		if pprofListen == "" {
			pprofListen = adminListen
		}
		// pprof 只有与 admin.listen 逐字相同（applyDefaults 后空值也已写成
		// admin.listen）时复用 admin mux；其他情况会启动独立 listener。
		if pprofListen != "" && pprofListen != adminListen {
			add("observability.pprof.listen", pprofListen)
		}
	}
	for i, a := range c.Accounts {
		owner := fmt.Sprintf("account[%d] (%s)", i, a.AccountRef().Key())
		listen := accountPlatformListen(a)
		if listen != "" {
			add(owner+platformListenField(a), listen)
		}
		for j, cc := range a.Connectors {
			if !cc.EnabledValue() {
				continue
			}
			if strings.TrimSpace(cc.Type) == "webhook" && cc.Webhook != nil && strings.TrimSpace(cc.Webhook.Listen) != "" {
				add(fmt.Sprintf("%s.connectors[%d] (%s).webhook.listen", owner, j, cc.Name), cc.Webhook.Listen)
			}
		}
	}
	return out
}

func accountPlatformListen(a AccountConfig) string {
	switch a.Platform {
	case "onebot":
		if a.OneBot.Mode == "reverse" || a.OneBot.Mode == "http_post" {
			return a.OneBot.Listen
		}
	case "telegram":
		if a.Telegram.Mode == "webhook" {
			return a.Telegram.Listen
		}
	case "satori":
		if a.Satori.Mode == "webhook" {
			return a.Satori.Listen
		}
	case "discord":
		if a.Discord.Mode == "interactions" {
			return a.Discord.Listen
		}
	case "qq":
		if a.QQ.Mode == "webhook" {
			return a.QQ.Listen
		}
	case "wechat":
		mode := a.WeChat.Mode
		if mode == "" {
			if a.WeChat.Secret != "" {
				mode = "ws"
			} else {
				mode = "webhook"
			}
		}
		if mode == "webhook" {
			return a.WeChat.Listen
		}
	}
	return ""
}

func platformListenField(a AccountConfig) string {
	switch a.Platform {
	case "onebot":
		return ".onebot.listen"
	case "telegram":
		return ".telegram.listen"
	case "satori":
		return ".satori.listen"
	case "discord":
		return ".discord.listen"
	case "qq":
		return ".qq.listen"
	case "wechat":
		return ".wechat.listen"
	default:
		return ".listen"
	}
}

func (c *Config) accountDirTargets() []configcheck.DirTarget {
	var out []configcheck.DirTarget
	for i, a := range c.Accounts {
		owner := fmt.Sprintf("account[%d] (%s)", i, a.AccountRef().Key())
		out = append(out,
			configcheck.NewDirTarget(owner, "spool_dir", a.SpoolDir),
			configcheck.NewDirTarget(owner, "outbox_dir", a.OutboxDir),
			configcheck.NewDirTarget(owner, "state_dir", a.StateDir),
		)
	}
	return out
}

// validateTopology 校验监听地址冲突与 per-account 数据目录重叠（#646）。
func (c *Config) validateTopology() error {
	if collisions := configcheck.FindListenCollisions(c.ListenerEndpoints()); len(collisions) > 0 {
		col := collisions[0]
		return fmt.Errorf(
			"config: listen address collision: %s %q conflicts with %s %q on port %d; each listener must bind a distinct host:port (pprof shares the admin listener only when observability.pprof.listen equals admin.listen)",
			col.First.Owner, strings.TrimSpace(col.First.Address),
			col.Second.Owner, strings.TrimSpace(col.Second.Address), col.Port)
	}
	if c.HA.AllowUnsafeSharedDirs {
		return nil
	}
	if collisions := configcheck.FindDirCollisions(c.accountDirTargets()); len(collisions) > 0 {
		col := collisions[0]
		relation := "is the same directory as"
		if col.Relation != "same" {
			relation = "overlaps (one path is nested inside the other)"
		}
		return fmt.Errorf(
			"config: directory collision: %s %s \"%s\" %s %s %s \"%s\"; per-account spool_dir/outbox_dir/state_dir must be distinct and non-nested to avoid concurrent WAL/outbox/state corruption (set distinct directories, or explicitly accept corruption risk with ha.allow_unsafe_shared_dirs: true)",
			col.First.Owner, col.First.Field, col.First.Path,
			relation,
			col.Second.Owner, col.Second.Field, col.Second.Path)
	}
	return nil
}
