// Package all 汇总分发版内置插件工厂。
//
// cmd/remilia 与 cmd/remilia-replay 共用同一份工厂列表，保证离线回放看到的
// matcher 集合与生产完全一致（#231）。
package all

import (
	"github.com/KomeiDiSanXian/remilia/v2/builtin/about"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/acl"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/admin"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/ai"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/antispam"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/auditlog"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/autoresponder"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/broadcast"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/customcommands"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/dice"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/help"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/identity"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/interactions"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/jobs"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/keywordfilter"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/lang"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/logviewer"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/messagelog"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/moderation"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/permission"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/ping"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/pluginctrl"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/ratelimit"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/remind"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/stats"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/subscription"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/updater"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/verifycode"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/welcome"
	"github.com/KomeiDiSanXian/remilia/v2/builtin/workflow"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// Factories 返回分发版内置插件工厂列表。
func Factories() []plugin.Factory {
	return []plugin.Factory{
		about.New,
		acl.New,
		admin.New,
		ai.New,
		antispam.New,
		auditlog.New,
		autoresponder.New,
		broadcast.New,
		customcommands.New,
		dice.New,
		help.New,
		identity.New,
		interactions.New,
		jobs.New,
		keywordfilter.New,
		lang.New,
		logviewer.New,
		messagelog.New,
		moderation.New,
		permission.New,
		ping.New,
		pluginctrl.New,
		ratelimit.New,
		remind.New,
		stats.New,
		subscription.New,
		updater.New,
		verifycode.New,
		welcome.New,
		workflow.New,
	}
}
