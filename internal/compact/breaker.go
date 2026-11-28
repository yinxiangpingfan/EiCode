// breaker.go 自动压缩熔断器:连续失败达到上限后停止自动触发,手动成功即重置。
package compact

import "sync"

// MaxAutoFailures 自动压缩连续失败熔断阈值。
const MaxAutoFailures = 3

// Breaker 会话级熔断状态。
type Breaker struct {
	mu       sync.Mutex
	failures int
	tripped  bool
}

// RecordSuccess 任意一次压缩成功:清零并恢复自动触发。
func (b *Breaker) RecordSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures, b.tripped = 0, false
}

// RecordFailure 自动压缩失败一次;达到 MaxAutoFailures 后熔断。
func (b *Breaker) RecordFailure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	if b.failures >= MaxAutoFailures {
		b.tripped = true
	}
}

// Tripped 自动触发是否已熔断。
func (b *Breaker) Tripped() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tripped
}

// Reset 新会话:清空状态。
func (b *Breaker) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures, b.tripped = 0, false
}
