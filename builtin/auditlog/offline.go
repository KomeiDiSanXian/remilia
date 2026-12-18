package auditlog

import (
	"context"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// offlineStore 是离线回放使用的空存储：不打开/创建生产审计文件，不执行保留清理。
type offlineStore struct{}

func (offlineStore) Append(context.Context, Record) error { return nil }

func (offlineStore) Search(context.Context, Filter) ([]Record, error) { return nil, nil }

func (offlineStore) Recent(context.Context, int) ([]Record, error) { return nil, nil }

func (offlineStore) Stats(context.Context, time.Time) (Stats, error) { return Stats{}, nil }

func (offlineStore) Cleanup(context.Context, time.Time) (int, error) { return 0, nil }

func (offlineStore) Close() error { return nil }

// offlineFromServices 报告当前 Host 是否为离线回放（#345）。
func offlineFromServices(services map[string]any) bool {
	offline, _ := services[plugin.ServiceOffline].(bool)
	return offline
}
