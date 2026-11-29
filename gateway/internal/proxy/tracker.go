package proxy

import (
	"sync"
	"sync/atomic"
)

type InflightTracker struct {
	counters sync.Map // endpoint -> atomic.Int64
	active   atomic.Pointer[map[string]struct{}]
	pickMu   sync.Mutex
}

func NewInflightTracker() *InflightTracker {
	return &InflightTracker{}
}

func (t *InflightTracker) counter(ep string) *atomic.Int64 {
	if v, ok := t.counters.Load(ep); ok {
		return v.(*atomic.Int64)
	}

	// endpoint not found, create a new counter for it
	v, _ := t.counters.LoadOrStore(ep, &atomic.Int64{})
	return v.(*atomic.Int64)
}

// Load returns the current inflight count for the given endpoint.
func (t *InflightTracker) Load(ep string) int64 {
	return t.counter(ep).Load()
}

// Acquire increments the inflight count for the given endpoint and returns the function to release it.
// release function 使用sync.Once做幂等处理.
// 未来可能增加重试/熔断时, 不能每个请求恰好释放一次, 这里使用sync.Once保证幂等性.
func (t *InflightTracker) Acquire(ep string) func() {
	c := t.counter(ep)
	c.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			c.Add(-1)
		})
	}
}

// 原子地选出endpoints中在途请求最少的endpoint, 并将其inflight计数加1, 返回该endpoint及释放函数.
func (t *InflightTracker) AcquireLeast(endpoints []string) (string, func()) {
	if len(endpoints) == 0 {
		return "", func() {}
	}

	t.pickMu.Lock()

	best, bestCount := endpoints[0], t.counter(endpoints[0])
	for _, ep := range endpoints[1:] {
		if c := t.counter(ep); c.Load() < bestCount.Load() {
			best, bestCount = ep, c
		}
	}
	bestCount.Add(1)
	t.pickMu.Unlock()

	var once sync.Once
	return best, func() {
		once.Do(func() {
			bestCount.Add(-1)
		})
	}
}

// Prune 同步当前活跃的 endpoint 集合，并回收已下线且在途请求归零的计数器，避免指标基数泄漏。
func (t *InflightTracker) Prune(active map[string]struct{}) {
	copied := make(map[string]struct{}, len(active))
	for ep := range active {
		copied[ep] = struct{}{}
	}
	t.active.Store(&copied)
	t.counters.Range(func(k, v any) bool {
		ep := k.(string)
		if _, ok := copied[ep]; !ok && v.(*atomic.Int64).Load() <= 0 {
			t.counters.Delete(k)
		}
		return true
	})
}

// Snapshot 返回全部计数的一份拷贝数据, 用于 Prometheus 采集与测试
func (t *InflightTracker) Snapshot() map[string]int64 {
	activePtr := t.active.Load()
	out := map[string]int64{}
	t.counters.Range(func(k, v any) bool {
		ep := k.(string)
		val := v.(*atomic.Int64).Load()
		if activePtr != nil {
			if _, ok := (*activePtr)[ep]; !ok && val <= 0 {
				t.counters.Delete(k)
				return true
			}
		}
		out[ep] = val
		return true
	})

	return out
}
