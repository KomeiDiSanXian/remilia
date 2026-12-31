package app

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
	"github.com/KomeiDiSanXian/remilia/v2/connector/poll"
	"github.com/KomeiDiSanXian/remilia/v2/connector/webhook"
	"github.com/KomeiDiSanXian/remilia/v2/identity"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/transport"
)

// ConnectorConfig 是账号级连接器配置（#439）。
//
// 连接器是附加到账号 Runtime 的非平台入站 Source；事件仍使用标准 event.Event
// wire 并进入普通 spool/engine/outbox 路径。type 为 webhook 或 poll，必须且只能
// 配置对应的子块；enabled 省略时默认为 true，false 时校验通过但不启动源。
type ConnectorConfig struct {
	Name    string                  `yaml:"name"`
	Type    string                  `yaml:"type"` // webhook | poll
	Enabled *bool                   `yaml:"enabled"`
	Webhook *ConnectorWebhookConfig `yaml:"webhook"`
	Poll    *ConnectorPollConfig    `yaml:"poll"`
	Mapping ConnectorMappingConfig  `yaml:"mapping"`
}

// EnabledValue 报告连接器是否启用（省略 enabled 时默认启用）。
func (c ConnectorConfig) EnabledValue() bool {
	return c.Enabled == nil || *c.Enabled
}

// ConnectorWebhookConfig 是签名 webhook 连接器配置。
type ConnectorWebhookConfig struct {
	Listen             string   `yaml:"listen"`
	Path               string   `yaml:"path"`
	Secret             string   `yaml:"secret"`
	SecretFile         string   `yaml:"secret_file"`
	SecretPrevious     string   `yaml:"secret_previous"`
	SecretPreviousFile string   `yaml:"secret_previous_file"`
	ReplayWindow       string   `yaml:"replay_window"`
	MaxBodyBytes       int64    `yaml:"max_body_bytes"`
	ContentTypes       []string `yaml:"content_types"`
	QueueSize          int      `yaml:"queue_size"`
	ReadHeaderTimeout  string   `yaml:"read_header_timeout"`
	ReadTimeout        string   `yaml:"read_timeout"`
	IdleTimeout        string   `yaml:"idle_timeout"`
	ShutdownTimeout    string   `yaml:"shutdown_timeout"`
}

// ConnectorPollConfig 是 RSS/Atom 条件轮询连接器配置。
type ConnectorPollConfig struct {
	URL            string            `yaml:"url"`
	Headers        map[string]string `yaml:"headers"`
	Secret         string            `yaml:"secret"`
	SecretFile     string            `yaml:"secret_file"`
	SecretHeader   string            `yaml:"secret_header"`
	SecretPrefix   string            `yaml:"secret_prefix"`
	Interval       string            `yaml:"interval"`
	Timeout        string            `yaml:"timeout"`
	MaxBodyBytes   int64             `yaml:"max_body_bytes"`
	MaxItems       int               `yaml:"max_items"`
	MaxSeen        int               `yaml:"max_seen"`
	BackoffInitial string            `yaml:"backoff_initial"`
	BackoffMax     string            `yaml:"backoff_max"`
	UserAgent      string            `yaml:"user_agent"`
}

// ConnectorMappingConfig 是 payload→Event 的模板映射配置。
type ConnectorMappingConfig struct {
	Kind         string `yaml:"kind"`
	ChatID       string `yaml:"chat_id"`
	ChatName     string `yaml:"chat_name"`
	ChatParentID string `yaml:"chat_parent_id"`
	IsGroup      bool   `yaml:"is_group"`
	IsDM         bool   `yaml:"is_dm"`
	UserID       string `yaml:"user_id"`
	UserName     string `yaml:"user_name"`
	Text         string `yaml:"text"`
	NativeID     string `yaml:"native_id"`
	OccurredAt   string `yaml:"occurred_at"`
}

func (m ConnectorMappingConfig) toConnector() connector.Mapping {
	return connector.Mapping{
		Kind:         m.Kind,
		ChatID:       m.ChatID,
		ChatName:     m.ChatName,
		ChatParentID: m.ChatParentID,
		IsGroup:      m.IsGroup,
		IsDM:         m.IsDM,
		UserID:       m.UserID,
		UserName:     m.UserName,
		Text:         m.Text,
		NativeID:     m.NativeID,
		OccurredAt:   m.OccurredAt,
	}
}

func connectorDuration(key, raw string) (time.Duration, error) {
	return parseConfigDuration(key, raw)
}

func (c ConnectorConfig) toWebhookConfig(account identity.AccountRef) (webhook.Config, error) {
	prefix := "webhook"
	if c.Webhook == nil {
		return webhook.Config{}, fmt.Errorf("%w: %s block is required for type webhook", connector.ErrInvalidConfig, prefix)
	}
	replayWindow, err := connectorDuration(prefix+".replay_window", c.Webhook.ReplayWindow)
	if err != nil {
		return webhook.Config{}, err
	}
	readHeaderTimeout, err := connectorDuration(prefix+".read_header_timeout", c.Webhook.ReadHeaderTimeout)
	if err != nil {
		return webhook.Config{}, err
	}
	readTimeout, err := connectorDuration(prefix+".read_timeout", c.Webhook.ReadTimeout)
	if err != nil {
		return webhook.Config{}, err
	}
	idleTimeout, err := connectorDuration(prefix+".idle_timeout", c.Webhook.IdleTimeout)
	if err != nil {
		return webhook.Config{}, err
	}
	shutdownTimeout, err := connectorDuration(prefix+".shutdown_timeout", c.Webhook.ShutdownTimeout)
	if err != nil {
		return webhook.Config{}, err
	}
	return webhook.Config{
		Account:            account,
		Name:               c.Name,
		ListenAddr:         c.Webhook.Listen,
		Path:               c.Webhook.Path,
		Secret:             c.Webhook.Secret,
		SecretFile:         c.Webhook.SecretFile,
		SecretPrevious:     c.Webhook.SecretPrevious,
		SecretPreviousFile: c.Webhook.SecretPreviousFile,
		ReplayWindow:       replayWindow,
		MaxBodyBytes:       c.Webhook.MaxBodyBytes,
		ContentTypes:       append([]string(nil), c.Webhook.ContentTypes...),
		QueueSize:          c.Webhook.QueueSize,
		ReadHeaderTimeout:  readHeaderTimeout,
		ReadTimeout:        readTimeout,
		IdleTimeout:        idleTimeout,
		ShutdownTimeout:    shutdownTimeout,
		Mapping:            c.Mapping.toConnector(),
	}, nil
}

func (c ConnectorConfig) toPollConfig(account identity.AccountRef, st state.Store) (poll.Config, error) {
	prefix := "poll"
	if c.Poll == nil {
		return poll.Config{}, fmt.Errorf("%w: %s block is required for type poll", connector.ErrInvalidConfig, prefix)
	}
	interval, err := connectorDuration(prefix+".interval", c.Poll.Interval)
	if err != nil {
		return poll.Config{}, err
	}
	timeout, err := connectorDuration(prefix+".timeout", c.Poll.Timeout)
	if err != nil {
		return poll.Config{}, err
	}
	backoffInitial, err := connectorDuration(prefix+".backoff_initial", c.Poll.BackoffInitial)
	if err != nil {
		return poll.Config{}, err
	}
	backoffMax, err := connectorDuration(prefix+".backoff_max", c.Poll.BackoffMax)
	if err != nil {
		return poll.Config{}, err
	}
	headers := make(map[string]string, len(c.Poll.Headers))
	maps.Copy(headers, c.Poll.Headers)
	return poll.Config{
		Account:        account,
		Name:           c.Name,
		State:          st,
		URL:            c.Poll.URL,
		Headers:        headers,
		Secret:         c.Poll.Secret,
		SecretFile:     c.Poll.SecretFile,
		SecretHeader:   c.Poll.SecretHeader,
		SecretPrefix:   c.Poll.SecretPrefix,
		Interval:       interval,
		Timeout:        timeout,
		MaxBodyBytes:   c.Poll.MaxBodyBytes,
		MaxItems:       c.Poll.MaxItems,
		MaxSeen:        c.Poll.MaxSeen,
		BackoffInitial: backoffInitial,
		BackoffMax:     backoffMax,
		UserAgent:      c.Poll.UserAgent,
		Mapping:        c.Mapping.toConnector(),
	}, nil
}

// validateAccountConnectors 校验账号下连接器配置（含禁用项），与启动路径共享。
func validateAccountConnectors(accountIndex int, ac AccountConfig) error {
	seen := make(map[string]struct{}, len(ac.Connectors))
	account := ac.AccountRef()
	for j, cc := range ac.Connectors {
		prefix := fmt.Sprintf("account[%d].connectors[%d]", accountIndex, j)
		if err := connector.ValidateName(strings.TrimSpace(cc.Name)); err != nil {
			return fmt.Errorf("config: %s: %w", prefix, err)
		}
		if _, dup := seen[cc.Name]; dup {
			return fmt.Errorf("config: %s: duplicate connector name %q", prefix, cc.Name)
		}
		seen[cc.Name] = struct{}{}
		ccPrefix := fmt.Sprintf("account[%d].connectors[%d] (%s)", accountIndex, j, cc.Name)
		switch strings.TrimSpace(cc.Type) {
		case string(connector.TypeWebhook):
			if cc.Poll != nil {
				return fmt.Errorf("config: %s: poll block is not allowed for type webhook", ccPrefix)
			}
			cfg, err := cc.toWebhookConfig(account)
			if err != nil {
				return fmt.Errorf("config: %s: %w", ccPrefix, err)
			}
			if err := cfg.Validate(); err != nil {
				return fmt.Errorf("config: %s: %w", ccPrefix, err)
			}
		case string(connector.TypePoll):
			if cc.Webhook != nil {
				return fmt.Errorf("config: %s: webhook block is not allowed for type poll", ccPrefix)
			}
			cfg, err := cc.toPollConfig(account, nil)
			if err != nil {
				return fmt.Errorf("config: %s: %w", ccPrefix, err)
			}
			if err := cfg.Validate(); err != nil {
				return fmt.Errorf("config: %s: %w", ccPrefix, err)
			}
		default:
			return fmt.Errorf("config: %s: unsupported connector type %q (webhook|poll)", ccPrefix, cc.Type)
		}
	}
	return nil
}

// buildAccountConnectors 构造账号启用的连接器源；State 必须是已按账号隔离的
// state.Store（BuildRuntime 在 scoped 之后调用）。
func buildAccountConnectors(ac AccountConfig, st state.Store) ([]transport.Source, error) {
	account := ac.AccountRef()
	var sources []transport.Source
	for j, cc := range ac.Connectors {
		if !cc.EnabledValue() {
			continue
		}
		prefix := fmt.Sprintf("connectors[%d] (%s)", j, cc.Name)
		switch strings.TrimSpace(cc.Type) {
		case string(connector.TypeWebhook):
			cfg, err := cc.toWebhookConfig(account)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", prefix, err)
			}
			src, err := webhook.New(cfg)
			if err != nil {
				closeTransportSources(sources)
				return nil, fmt.Errorf("%s: %w", prefix, err)
			}
			sources = append(sources, src)
		case string(connector.TypePoll):
			cfg, err := cc.toPollConfig(account, st)
			if err != nil {
				closeTransportSources(sources)
				return nil, fmt.Errorf("%s: %w", prefix, err)
			}
			src, err := poll.New(cfg)
			if err != nil {
				closeTransportSources(sources)
				return nil, fmt.Errorf("%s: %w", prefix, err)
			}
			sources = append(sources, src)
		default:
			closeTransportSources(sources)
			return nil, fmt.Errorf("%s: unsupported connector type %q", prefix, cc.Type)
		}
	}
	return sources, nil
}

func closeTransportSources(sources []transport.Source) {
	for _, src := range sources {
		if src == nil {
			continue
		}
		_ = src.Close(context.Background())
	}
}
