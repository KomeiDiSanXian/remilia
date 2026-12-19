package harness

import (
	"context"
	"sync"
)

// RunFixtures 并发执行 fixture 列表；每个 fixture 使用独立 Session/状态 Store，
// 结果按输入顺序返回，保证并行执行不影响输出顺序与隔离性。
func RunFixtures(ctx context.Context, base Options, fixtures []Fixture, concurrency int) []FixtureResult {
	if ctx == nil {
		ctx = context.Background()
	}
	results := make([]FixtureResult, len(fixtures))
	if len(fixtures) == 0 {
		return results
	}
	if concurrency <= 0 {
		concurrency = 4
	}
	if concurrency > len(fixtures) {
		concurrency = len(fixtures)
	}
	indices := make(chan int)
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for range concurrency {
		go func() {
			defer wg.Done()
			for index := range indices {
				fx := fixtures[index]
				if err := ctx.Err(); err != nil {
					results[index] = FixtureResult{
						Name:  fx.Name,
						Path:  fx.Path,
						Diffs: []Diff{{Message: err.Error()}},
						Error: err.Error(),
					}
					continue
				}
				result, err := RunFixture(ctx, base, fx)
				if err != nil {
					if result.Error == "" {
						result.Error = err.Error()
					}
					if len(result.Diffs) == 0 {
						result.Diffs = []Diff{{Message: result.Error}}
					}
					result.Passed = false
				}
				results[index] = result
			}
		}()
	}
	for i := range fixtures {
		select {
		case <-ctx.Done():
			// 仍把剩余任务交给 worker 标记为取消，保持结果长度与输入顺序一致。
			indices <- i
		case indices <- i:
		}
	}
	close(indices)
	wg.Wait()
	return results
}
