package plugin

// 进程级只读服务的键名。分发版入口把它们放进 HostConfig.Services，
// Host 会复制到每个插件的 Context.Services。
const (
	// ServiceVersion 是运行期版本信息（[VersionInfo]）。
	ServiceVersion = "version"
	// ServiceShutdown 是请求进程优雅退出的回调（func()）。
	// 未注入时插件应回退到平台默认行为（Unix SIGTERM / Windows 直接退出）。
	ServiceShutdown = "shutdown"
	// ServiceDraining 是节点/账号的 drain 状态查询（func() bool 或 bool）。
	// 由 #236 提供；未注入表示没有 drain 保护。
	ServiceDraining = "draining"
	// ServiceOffline 为 true 时表示离线回放进程，禁止自更新。
	ServiceOffline = "offline"
	// ServiceMedia 是节点级内容寻址媒体缓存（*media.Cache，#238）。
	// 未注入表示未启用媒体缓存。
	ServiceMedia = "media"
	// ServiceInteractions 是账号级交互回调路由（*interaction.Router，#235）。
	//
	// 由 builtin/interactions 插件在 Setup 时导出；需要直接调用 Router（而不是
	// engine.Context.OnInteraction）的插件声明 Deps: []string{"interactions"}
	// 后从 Context.Services[ServiceInteractions] 取得。未启用该插件时引擎的
	// OnInteraction 返回 engine.ErrInteractionServiceMissing。
	ServiceInteractions = "interactions"
	// ServiceScheduler 是调度器默认配置与声明式作业定义（scheduler.ServiceConfig，#431）。
	ServiceScheduler = "scheduler"
	// ServiceAITools 是当前 Host 的插件 AI 工具目录（*ai.ToolHub，#435）。
	//
	// Host 自动注入并共享给同 Host 的插件；插件通过 Context.AITools 注册/
	// 注销工具，builtin/ai 通过 Context.Services[ServiceAITools] 读取并使用。
	ServiceAITools = "ai.tools"
)

// VersionInfo 是运行期版本信息，由分发版入口注入到
// Context.Services[ServiceVersion]。
//
// Distribution 对应 distribution 版本（remilia-v2.x.y 去掉 remilia-v- 前缀），
// Framework 对应 framework 版本（v2.x.y）。零值或 Distribution=="dev"
// 表示本地构建，更新器无法可靠比较版本。
type VersionInfo struct {
	Distribution string
	Framework    string
	Commit       string
	Built        string
}
