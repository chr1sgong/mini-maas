package proxy

import (
	"log"
	"sync"
	"time"

	"github.com/mini-maas/gateway/internal/metrics"
)

// CircuitState 表示单个上游端点的熔断状态（与 Prometheus 指标值对齐）。
type CircuitState int

const (
	StateClosed   CircuitState = 0
	StateHalfOpen CircuitState = 1
	StateOpen     CircuitState = 2
)

func (s CircuitState) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateHalfOpen:
		return "half_open"
	case StateOpen:
		return "open"
	default:
		return "unknown"
	}
}

// Outcome 表示一次上游调用对熔断状态机的反馈结果。
type Outcome int

const (
	// OutcomeNeutral 不计成功也不计失败（如客户端取消、上游 4xx），在 HalfOpen 时安全归还探测名额。
	OutcomeNeutral Outcome = iota
	// OutcomeSuccess 表示上游健康响应（2xx 且拿到有效首块数据）。
	OutcomeSuccess
	// OutcomeFailure 表示上游故障（建连/传输失败、首包超时、5xx 或首包前异常断连）。
	OutcomeFailure
)

// CircuitBreakerConfig 配置实例级被动熔断器。
type CircuitBreakerConfig struct {
	Enabled             bool
	ConsecutiveFailures int
	OpenTimeout         time.Duration
	HalfOpenMaxProbes   int
	HalfOpenSuccesses   int
}

// DefaultCircuitBreakerConfig 返回默认熔断配置。
func DefaultCircuitBreakerConfig() CircuitBreakerConfig {
	return CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 3,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	}
}

type endpointCircuit struct {
	mu                  sync.Mutex
	state               CircuitState
	consecutiveFailures int
	openUntil           time.Time
	probesInFlight      int
	halfOpenSuccesses   int
}

// CircuitBreaker 实现按 endpoint 隔离的三态被动熔断器（Closed / Open / HalfOpen）。
//
// 采用「CanTry 只读过滤 + Acquire 选点后抢占 Lease」两阶段协议，避免过滤阶段误耗 HalfOpen 探测名额。
type CircuitBreaker struct {
	cfg CircuitBreakerConfig
	now func() time.Time

	mu        sync.RWMutex
	endpoints map[string]*endpointCircuit
	active    map[string]struct{}
}

// NewCircuitBreaker 构造使用系统时钟的被动熔断器。
func NewCircuitBreaker(cfg CircuitBreakerConfig) *CircuitBreaker {
	return NewCircuitBreakerWithClock(cfg, time.Now)
}

// NewCircuitBreakerWithClock 构造可注入时钟的被动熔断器，便于单元测试确定性推进时间。
func NewCircuitBreakerWithClock(cfg CircuitBreakerConfig, nowFn func() time.Time) *CircuitBreaker {
	if nowFn == nil {
		nowFn = time.Now
	}
	if cfg.Enabled {
		if cfg.ConsecutiveFailures <= 0 {
			cfg.ConsecutiveFailures = DefaultCircuitBreakerConfig().ConsecutiveFailures
		}
		if cfg.OpenTimeout <= 0 {
			cfg.OpenTimeout = DefaultCircuitBreakerConfig().OpenTimeout
		}
		if cfg.HalfOpenMaxProbes <= 0 {
			cfg.HalfOpenMaxProbes = DefaultCircuitBreakerConfig().HalfOpenMaxProbes
		}
		if cfg.HalfOpenSuccesses <= 0 {
			cfg.HalfOpenSuccesses = DefaultCircuitBreakerConfig().HalfOpenSuccesses
		}
	}
	return &CircuitBreaker{
		cfg:       cfg,
		now:       nowFn,
		endpoints: make(map[string]*endpointCircuit),
	}
}

func (cb *CircuitBreaker) get(ep string) *endpointCircuit {
	cb.mu.RLock()
	ec := cb.endpoints[ep]
	cb.mu.RUnlock()
	return ec
}

func (cb *CircuitBreaker) getOrCreate(ep string) *endpointCircuit {
	cb.mu.RLock()
	ec := cb.endpoints[ep]
	cb.mu.RUnlock()
	if ec != nil {
		return ec
	}

	cb.mu.Lock()
	defer cb.mu.Unlock()
	if ec = cb.endpoints[ep]; ec != nil {
		return ec
	}
	ec = &endpointCircuit{state: StateClosed}
	cb.endpoints[ep] = ec
	return ec
}

// CanTry 在候选过滤阶段只读判断端点当前是否可尝试，不修改熔断状态、不占用半开探测名额。
func (cb *CircuitBreaker) CanTry(ep string) bool {
	if cb == nil || !cb.cfg.Enabled {
		return true
	}
	ec := cb.get(ep)
	if ec == nil {
		return true
	}
	now := cb.now()
	ec.mu.Lock()
	defer ec.mu.Unlock()
	switch ec.state {
	case StateClosed:
		return true
	case StateOpen:
		return !now.Before(ec.openUntil)
	case StateHalfOpen:
		return ec.probesInFlight < cb.cfg.HalfOpenMaxProbes
	default:
		return true
	}
}

// BreakerLease 表示一次已获熔断器放行的上游尝试租约，调用方必须通过 Finish 幂等归还。
type BreakerLease struct {
	cb      *CircuitBreaker
	ep      string
	ec      *endpointCircuit
	isProbe bool
	once    sync.Once
}

// Finish 幂等地将本次尝试结果反馈给熔断器；多次调用仅首次生效。
func (l *BreakerLease) Finish(outcome Outcome) {
	if l == nil || l.cb == nil || !l.cb.cfg.Enabled || l.ec == nil {
		return
	}
	l.once.Do(func() {
		now := l.cb.now()
		l.ec.mu.Lock()
		defer l.ec.mu.Unlock()

		if l.isProbe && l.ec.probesInFlight > 0 {
			l.ec.probesInFlight--
		}

		switch outcome {
		case OutcomeNeutral:
			// 不改变连续失败或状态；若为半开探测，上面已安全归还 probesInFlight。
		case OutcomeSuccess:
			switch l.ec.state {
			case StateClosed:
				l.ec.consecutiveFailures = 0
			case StateHalfOpen:
				l.ec.halfOpenSuccesses++
				if l.ec.halfOpenSuccesses >= l.cb.cfg.HalfOpenSuccesses {
					l.ec.state = StateClosed
					l.ec.consecutiveFailures = 0
					l.ec.halfOpenSuccesses = 0
					l.ec.openUntil = time.Time{}
					log.Printf("circuit_breaker endpoint=%s transition=half_open->closed", l.ep)
				}
			}
		case OutcomeFailure:
			l.cb.recordFailureLocked(l.ep, l.ec, now)
		}
	})
}

// Acquire 在 Picker 选中端点后原子抢占放行租约；若端点已处于 Open 冷却期或 HalfOpen 探测名额已满则返回 false。
func (cb *CircuitBreaker) Acquire(ep string) (*BreakerLease, bool) {
	if cb == nil || !cb.cfg.Enabled {
		return &BreakerLease{}, true
	}
	ec := cb.getOrCreate(ep)
	now := cb.now()

	ec.mu.Lock()
	defer ec.mu.Unlock()

	switch ec.state {
	case StateClosed:
		return &BreakerLease{cb: cb, ep: ep, ec: ec, isProbe: false}, true
	case StateOpen:
		if now.Before(ec.openUntil) {
			return nil, false
		}
		ec.state = StateHalfOpen
		ec.probesInFlight = 1
		ec.halfOpenSuccesses = 0
		log.Printf("circuit_breaker endpoint=%s transition=open->half_open", ep)
		return &BreakerLease{cb: cb, ep: ep, ec: ec, isProbe: true}, true
	case StateHalfOpen:
		if ec.probesInFlight >= cb.cfg.HalfOpenMaxProbes {
			return nil, false
		}
		ec.probesInFlight++
		return &BreakerLease{cb: cb, ep: ep, ec: ec, isProbe: true}, true
	default:
		return &BreakerLease{cb: cb, ep: ep, ec: ec, isProbe: false}, true
	}
}

// RecordFailure 记录一次非租约内的上游故障（例如流式响应传输中途发生的非客户端取消读错误）。
func (cb *CircuitBreaker) RecordFailure(ep string) {
	if cb == nil || !cb.cfg.Enabled {
		return
	}
	ec := cb.getOrCreate(ep)
	now := cb.now()
	ec.mu.Lock()
	defer ec.mu.Unlock()
	cb.recordFailureLocked(ep, ec, now)
}

func (cb *CircuitBreaker) recordFailureLocked(ep string, ec *endpointCircuit, now time.Time) {
	switch ec.state {
	case StateClosed:
		ec.consecutiveFailures++
		if ec.consecutiveFailures >= cb.cfg.ConsecutiveFailures {
			ec.state = StateOpen
			ec.openUntil = now.Add(cb.cfg.OpenTimeout)
			ec.halfOpenSuccesses = 0
			metrics.CircuitBreakerTrips.WithLabelValues(ep).Inc()
			log.Printf("circuit_breaker endpoint=%s transition=closed->open consecutive_failures=%d open_timeout=%s",
				ep, ec.consecutiveFailures, cb.cfg.OpenTimeout)
		}
	case StateHalfOpen:
		ec.state = StateOpen
		ec.openUntil = now.Add(cb.cfg.OpenTimeout)
		ec.halfOpenSuccesses = 0
		metrics.CircuitBreakerTrips.WithLabelValues(ep).Inc()
		log.Printf("circuit_breaker endpoint=%s transition=half_open->open open_timeout=%s", ep, cb.cfg.OpenTimeout)
	case StateOpen:
		// 已处于 Open 状态，忽略此前在途并发请求的滞后失败，避免重复计数或反复推后冷却截止时间。
	}
}

// State 返回单个端点的当前状态（用于测试与调试）。
func (cb *CircuitBreaker) State(ep string) CircuitState {
	if cb == nil || !cb.cfg.Enabled {
		return StateClosed
	}
	ec := cb.get(ep)
	if ec == nil {
		return StateClosed
	}
	ec.mu.Lock()
	defer ec.mu.Unlock()
	return ec.state
}

// Prune 同步当前活跃端点集合，并清理已下线且无在途探测的熔断状态，防止内存与指标基数泄漏。
func (cb *CircuitBreaker) Prune(active map[string]struct{}) {
	if cb == nil {
		return
	}
	copied := make(map[string]struct{}, len(active))
	for ep := range active {
		copied[ep] = struct{}{}
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.active = copied
	for ep, ec := range cb.endpoints {
		if _, ok := copied[ep]; ok {
			continue
		}
		ec.mu.Lock()
		idle := ec.probesInFlight <= 0
		ec.mu.Unlock()
		if idle {
			delete(cb.endpoints, ep)
		}
	}
}

// Snapshot 返回活跃端点的熔断状态快照（0=closed, 1=half_open, 2=open），供 Prometheus Collector 采集。
func (cb *CircuitBreaker) Snapshot() map[string]int {
	if cb == nil {
		return map[string]int{}
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()

	out := make(map[string]int, len(cb.active)+len(cb.endpoints))
	for ep := range cb.active {
		out[ep] = int(StateClosed)
	}
	for ep, ec := range cb.endpoints {
		ec.mu.Lock()
		state := ec.state
		idle := ec.probesInFlight <= 0
		ec.mu.Unlock()

		if cb.active != nil {
			if _, ok := cb.active[ep]; !ok && idle {
				delete(cb.endpoints, ep)
				continue
			}
		}
		out[ep] = int(state)
	}
	return out
}
