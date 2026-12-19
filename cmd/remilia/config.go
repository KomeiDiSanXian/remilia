package main

import (
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/trust"
)

// 配置类型已移到 internal/app，供 cmd/remilia-replay 等入口复用（#231）。
// 这里保留别名，避免 cmd/remilia 的行为和测试发生无关变化；配置校验
// （node 模式共享 Redis、admin/pprof、state.max_entries、插件名等）全部在
// internal/app 中执行，--check 与启动路径行为一致。
type (
	Config                 = app.Config
	LoggingConfig          = app.LoggingConfig
	ReloadConfig           = app.ReloadConfig
	ObservabilityConfig    = app.ObservabilityConfig
	TracingConfig          = app.TracingConfig
	PProfConfig            = app.PProfConfig
	CoreDumpConfig         = app.CoreDumpConfig
	DLQConfig              = app.DLQConfig
	I18NConfig             = app.I18NConfig
	StateConfig            = app.StateConfig
	MediaConfig            = app.MediaConfig
	MediaObjectStoreConfig = app.MediaObjectStoreConfig
	AdminConfig            = app.AdminConfig
	AdminTokenConfig       = app.AdminTokenConfig
	NodeConfig             = app.NodeConfig
	AccountConfig          = app.AccountConfig
	TelegramConfig         = app.TelegramConfig
	MilkyConfig            = app.MilkyConfig
	SatoriConfig           = app.SatoriConfig
	DiscordConfig          = app.DiscordConfig
	QQConfig               = app.QQConfig
	WeChatConfig           = app.WeChatConfig
	TerminalConfig         = app.TerminalConfig
	OneBotConfig           = app.OneBotConfig
	HAConfig               = app.HAConfig
	OutboxConfig           = app.OutboxConfig
	LeaseConfig            = app.LeaseConfig
	SpoolConfig            = app.SpoolConfig
	ConnectorConfig        = app.ConnectorConfig
	ConnectorWebhookConfig = app.ConnectorWebhookConfig
	ConnectorPollConfig    = app.ConnectorPollConfig
	ConnectorMappingConfig = app.ConnectorMappingConfig
	ReplayConfig           = app.ReplayConfig
	CassetteConfig         = app.CassetteConfig
	PluginTrustConfig      = trust.Config
)

// LoadConfig 读取并校验 v2 配置。
var LoadConfig = app.LoadConfig

// ParseConfig 解析、填充默认值并校验配置字节。
//
// 配置监听器使用它实现“先校验后应用”；与 LoadConfig 共用同一条路径。
var ParseConfig = app.ParseConfig

// pluginAliases 保留 master 配置名回归测试使用的包内视图（#285）。
var pluginAliases = app.PluginAliases

// duration 解析时长字符串；非法值返回 0（配置校验已提前拦截）。
func duration(s string) time.Duration {
	return app.Duration(s)
}
