package messagelog

import (
	"context"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/plugin"
)

// offlineStore 是离线回放使用的空存储：不打开/创建生产目录，不执行保留清理。
type offlineStore struct{}

func (offlineStore) Append(context.Context, record) error { return nil }

func (offlineStore) Tail(context.Context, int) ([]record, error) { return nil, nil }

func (offlineStore) Query(context.Context, queryFilter) ([]record, error) { return nil, nil }

func (offlineStore) Stats(context.Context, statsFilter) (historyStats, error) {
	return historyStats{}, nil
}

func (offlineStore) Cleanup(context.Context, time.Time) (int, error) { return 0, nil }

func (offlineStore) Close() error { return nil }

// offlineFromServices 报告当前 Host 是否为离线回放（#345）。
func offlineFromServices(services map[string]any) bool {
	offline, _ := services[plugin.ServiceOffline].(bool)
	return offline
}
