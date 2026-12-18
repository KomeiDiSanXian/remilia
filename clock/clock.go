// Package clock 提供可注入的时间、随机数与 ID 生成原语。
//
// 生产默认实现使用真实时间（time.Now）、操作系统随机源与加密随机 ID；测试和
// 确定性回放可以通过 Source 注入虚拟时钟、固定种子随机数和可复现 ID 序列。
// 所有实现都不使用包级可变状态，可以安全地并发使用。
package clock

import (
	"crypto/rand"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Clock 是当前时间来源。
type Clock interface {
	Now() time.Time
}

// Func 把函数适配为 Clock。
type Func func() time.Time

// Now 实现 Clock；nil 函数回退到 time.Now。
func (f Func) Now() time.Time {
	if f == nil {
		return time.Now()
	}
	return f()
}

// System 是真实系统时钟（time.Now）。
type System struct{}

// Now 实现 Clock。
func (System) Now() time.Time { return time.Now() }

// Random 是随机数来源。
type Random interface {
	Uint64() uint64
	IntN(n int) int
	Float64() float64
	Read(p []byte) (int, error)
}

type lockedRand struct {
	mu sync.Mutex
	r  *mrand.Rand
}

func newLockedRand(r *mrand.Rand) *lockedRand { return &lockedRand{r: r} }

func (r *lockedRand) Uint64() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.Uint64()
}

// IntN 返回 [0,n) 区间内的伪随机整数；n <= 0 时返回 0。
func (r *lockedRand) IntN(n int) int {
	if n <= 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.IntN(n)
}

func (r *lockedRand) Float64() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.Float64()
}

func (r *lockedRand) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for n < len(p) {
		v := r.r.Uint64()
		for i := 0; i < 8 && n < len(p); i++ {
			p[n] = byte(v >> (8 * i))
			n++
		}
	}
	return n, nil
}

// NewRandom 返回带独立熵种子的真实随机源（ChaCha8，进程内无共享状态）。
func NewRandom() Random {
	var seed [32]byte
	if _, err := rand.Read(seed[:]); err != nil {
		// crypto/rand 失败时仍然给出一个可用的非确定性序列，避免 panic。
		return newLockedRand(mrand.New(mrand.NewPCG(uint64(time.Now().UnixNano()), uint64(os.Getpid()))))
	}
	return newLockedRand(mrand.New(mrand.NewChaCha8(seed)))
}

// NewSeededRandom 返回由 seed 确定的可复现随机源。
//
// 相同 seed 在任意进程/平台产生相同序列；不同 seed 产生不同序列。
func NewSeededRandom(seed uint64) Random {
	a := splitMix64(seed ^ 0x9e3779b97f4a7c15)
	b := splitMix64(a ^ 0xbf58476d1ce4e5b9)
	return newLockedRand(mrand.New(mrand.NewPCG(a, b)))
}

func splitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// IDGenerator 生成调用方提供的稳定前缀 ID。
type IDGenerator interface {
	NewID(prefix string) string
}

type systemIDs struct {
	seq atomic.Uint64
}

// NewIDGenerator 返回生产默认 ID 生成器（crypto/rand.Text）。
func NewIDGenerator() IDGenerator { return &systemIDs{} }

func (g *systemIDs) NewID(prefix string) string {
	id := rand.Text()
	g.seq.Add(1)
	if prefix == "" {
		return id
	}
	return prefix + "-" + id
}

type seededIDs struct {
	mu  sync.Mutex
	r   *mrand.Rand
	seq uint64
}

// NewSeededIDGenerator 返回由 seed 确定的可复现 ID 生成器。
//
// 每次调用递增序号并混入独立随机流，保证同一生成器内 ID 不重复，且相同 seed
// 的相同调用序列跨运行完全一致。
func NewSeededIDGenerator(seed uint64) IDGenerator {
	a := splitMix64(seed ^ 0xd1b54a32d192ed03)
	b := splitMix64(a ^ 0x94d049bb133111eb)
	return &seededIDs{r: mrand.New(mrand.NewPCG(a, b))}
}

func (g *seededIDs) NewID(prefix string) string {
	g.mu.Lock()
	g.seq++
	seq := g.seq
	v := g.r.Uint64()
	g.mu.Unlock()
	id := fmt.Sprintf("%016x%08x", v, seq)
	if prefix == "" {
		return id
	}
	return prefix + "-" + id
}

// Source 是一组可注入的运行时原语。
//
// 零值字段由 Normalize 补齐为真实默认实现；同一 Source 传给 engine、scheduler、
// runtime 与 plugin.Host 后，四处看到一致的时间/随机/ID 序列。
type Source struct {
	Clock       Clock
	Random      Random
	IDGenerator IDGenerator
}

// Real 返回真实默认原语。
func Real() Source {
	return Source{
		Clock:       System{},
		Random:      NewRandom(),
		IDGenerator: NewIDGenerator(),
	}
}

// Deterministic 返回可复现的随机/ID 原语；Clock 默认为 System，由调用方按需
// 替换为 Virtual。
func Deterministic(seed uint64) Source {
	return Source{
		Clock:       System{},
		Random:      NewSeededRandom(seed),
		IDGenerator: NewSeededIDGenerator(seed),
	}
}

// Normalize 补齐零值字段；nil Source 也会得到完整集合。调用方应保留返回的
// Source 而不是反复 Normalize 零值（否则会反复创建新的随机源）。
func Normalize(s Source) Source {
	if s.Clock == nil {
		s.Clock = System{}
	}
	if s.Random == nil {
		s.Random = NewRandom()
	}
	if s.IDGenerator == nil {
		s.IDGenerator = NewIDGenerator()
	}
	return s
}

// Now 返回当前时间；nil Clock 回退到 time.Now。
func (s Source) Now() time.Time {
	if s.Clock == nil {
		return time.Now()
	}
	return s.Clock.Now()
}

// NewID 生成 ID；nil 生成器回退到真实生成器。
func (s Source) NewID(prefix string) string {
	if s.IDGenerator == nil {
		return NewIDGenerator().NewID(prefix)
	}
	return s.IDGenerator.NewID(prefix)
}

// IntN 返回 [0,n) 随机数；nil 随机源回退到真实随机源。
func (s Source) IntN(n int) int {
	if s.Random == nil {
		return NewRandom().IntN(n)
	}
	return s.Random.IntN(n)
}

// Float64 返回 [0,1) 随机数；nil 随机源回退到真实随机源。
func (s Source) Float64() float64 {
	if s.Random == nil {
		return NewRandom().Float64()
	}
	return s.Random.Float64()
}
