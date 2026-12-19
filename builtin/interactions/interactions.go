// Package interactions 是框架级按钮回调路由插件（#235）。
//
// 它在账号 Host 中注册一个 KindInteraction matcher，把事件交给
// interaction.Router：按 token 校验会话/用户/TTL、单次消费、去重，再调用
// 插件注册的 handler。Router 同时作为本插件的实例导出到
// Services["interactions"]，并在引擎上注入为 InteractionService，因此插件
// 可以直接用 engine.Context.OnInteraction 发送带 token 的按钮。
//
// 未知 token 只记录一条带类型的 debug 日志并返回 nil：它可能是旧消息、
// 其它账号的交互或尚未注册的回调，不能阻断其它 KindInteraction handler。
package interactions

import (
	"errors"
	"log/slog"

	"github.com/KomeiDiSanXian/remilia/v2/engine"
	"github.com/KomeiDiSanXian/remilia/v2/event"
	"github.com/KomeiDiSanXian/remilia/v2/interaction"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/state"
)

// New 返回插件工厂描述符。
func New() *plugin.Descriptor {
	return &plugin.Descriptor{
		Manifest: plugin.Manifest{
			APIVersion:      "v2",
			Name:            "interactions",
			Version:         "2.1.0",
			Description:     "按钮回调 token 路由（#235）",
			Scope:           plugin.ScopeAccount,
			Source:          plugin.SourceBuiltin,
			Isolation:       plugin.IsolationInProc,
			StateNamespaces: []string{"interaction"},
		},
		Setup:    setup,
		Teardown: teardown,
	}
}

// setup 构造 Router、注入引擎并注册 KindInteraction matcher。
func setup(pctx *plugin.Context) (any, error) {
	if pctx.Engine == nil {
		return nil, errors.New("interactions: engine is required")
	}
	st := pctx.State
	if st == nil {
		st = state.NewMemory()
	}
	tenant, platform, account := "", "", ""
	if pctx.Account != nil {
		tenant, platform, account = pctx.Account.Tenant, pctx.Account.Platform, pctx.Account.Account
	}
	log := pctx.Logger
	if log == nil {
		log = slog.Default()
	}
	router := interaction.NewRouter(interaction.Options{
		Store:    st,
		Engine:   pctx.Engine,
		FSM:      pctx.FSM,
		Logger:   log,
		Tenant:   tenant,
		Platform: platform,
		Account:  account,
		Now:      pctx.Now,
	})
	pctx.Engine.SetInteractionService(router)
	// 非 Block：即使本插件不处理（未知 token / 重复投递），其它 matcher 仍可
	// 继续看到该事件。优先级在 fsm 路由（-1000）之后、业务命令之前。
	pctx.Engine.On(event.KindInteraction).
		ID("interactions/dispatch").
		Priority(-900).
		Handle(dispatch(router, log))
	return router, nil
}

func teardown(pctx *plugin.Context) error {
	if pctx == nil || pctx.Engine == nil {
		return nil
	}
	pctx.Engine.SetInteractionService(nil)
	return nil
}

func dispatch(router *interaction.Router, log *slog.Logger) engine.Handler {
	return func(c *engine.Context) error {
		res, err := router.Route(c)
		if err != nil {
			// #385：存储故障/handler 失败必须返回给 engine/runtime，触发重试/DLQ，
			// 不能在前端按“用户点错”静默吞掉并提交事件。
			if res.Outcome != interaction.OutcomeFailed {
				log.Warn("interactions: interaction route failed",
					"token", res.Token, "outcome", string(res.Outcome), "error", err)
			}
			return err
		}
		switch res.Outcome {
		case interaction.OutcomeHandled, interaction.OutcomeFailed:
			return nil
		case interaction.OutcomeIgnored, interaction.OutcomeNoToken:
			return nil
		case interaction.OutcomeDuplicate:
			log.Debug("interactions: duplicate delivery ignored",
				"token", res.Token, "outcome", string(res.Outcome))
			return nil
		case interaction.OutcomeNoHandler:
			kind := ""
			if res.Record.HandlerDescriptor != nil {
				kind = res.Record.HandlerDescriptor.Kind
			}
			log.Warn("interactions: token has no handler in this process (missing descriptor or handler?)",
				"token", res.Token, "handler", res.Record.Handler, "kind", kind,
				"outcome", string(res.Outcome), "error", res.Err)
			return nil
		default:
			log.Debug("interactions: interaction rejected",
				"token", res.Token, "outcome", string(res.Outcome), "error", res.Err)
			return nil
		}
	}
}
