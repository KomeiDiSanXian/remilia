package app

import (
	"context"
	"fmt"

	"github.com/KomeiDiSanXian/remilia/v2/spool"
	"github.com/KomeiDiSanXian/remilia/v2/spool/redisstream"
	"github.com/KomeiDiSanXian/remilia/v2/spool/wal"
)

// OpenHistorian 打开账号 spool 的只读历史源（#231）。
//
// WAL 后端不会打开写句柄、不会恢复/压缩/trim，因此可以在生产进程运行时
// 做 shadow replay；Redis 后端只发 XRANGE，不读写 commit/done 键。
// 返回的 closer 必须调用（WAL 为 no-op）。
func OpenHistorian(ctx context.Context, cfg *Config, ac AccountConfig) (spool.Historian, func() error, error) {
	noop := func() error { return nil }
	switch cfg.HA.Spool.Backend {
	case "wal":
		reader, err := wal.OpenHistory(wal.HistoryConfig{Dir: ac.SpoolDir})
		if err != nil {
			return nil, nil, err
		}
		return reader, noop, nil
	case "redis":
		s, err := redisstream.Open(ctx, redisstream.Config{
			Account: ac.AccountRef(),
			Addr:    cfg.HA.Spool.Addr,
		})
		if err != nil {
			return nil, nil, err
		}
		return s, s.Close, nil
	default:
		return nil, nil, fmt.Errorf("unsupported spool backend %q", cfg.HA.Spool.Backend)
	}
}
