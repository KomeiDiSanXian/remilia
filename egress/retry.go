package egress

import (
	"errors"
	"math/rand/v2"
)

// RetryableError 强制把错误标记为可重试。
type RetryableError struct {
	Err error
}

// Error 实现 error。
func (e *RetryableError) Error() string {
	if e.Err == nil {
		return "egress: retryable error"
	}
	return e.Err.Error()
}

// Unwrap 返回底层错误。
func (e *RetryableError) Unwrap() error { return e.Err }

// Retryable 实现重试分类接口。
func (e *RetryableError) Retryable() bool { return true }

// PermanentError 强制把错误标记为不可重试（直接进入 DLQ）。
type PermanentError struct {
	Err error
}

// Error 实现 error。
func (e *PermanentError) Error() string {
	if e.Err == nil {
		return "egress: permanent error"
	}
	return e.Err.Error()
}

// Unwrap 返回底层错误。
func (e *PermanentError) Unwrap() error { return e.Err }

// Retryable 实现重试分类接口。
func (e *PermanentError) Retryable() bool { return false }

// IsRetryable 报告错误是否值得重试。
//
// 实现 Retryable() bool 的错误（StatusError/RetryableError/PermanentError）
// 使用自身分类；其余错误（网络、超时、EOF）默认重试。
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	var classified interface{ Retryable() bool }
	if errors.As(err, &classified) {
		return classified.Retryable()
	}
	return true
}

func randFloat() float64 { return rand.Float64() }
