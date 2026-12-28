package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mini-maas/gateway/internal/metrics"
	"github.com/mini-maas/gateway/internal/openai"
	"github.com/mini-maas/gateway/internal/routetable"
)

const (
	RetryReasonTransportError = "transport_error"
	RetryReasonStatus5xx      = "status_5xx"
	RetryReasonTimeout        = "timeout"
	RetryReasonFirstByteError = "first_byte_error"

	ReasonCircuitOpen = "circuit-open"

	firstChunkPeekBytes = 4096
	drainDiscardBytes   = 4096
)

var (
	// ErrNoEndpoints 表示模型当前在路由表中没有任何就绪端点。
	ErrNoEndpoints = errors.New("no ready endpoints for model")
	// ErrAllEndpointsCircuitOpen 表示模型的所有端点均处于被动熔断隔离状态（或半开探测名额已满）。
	ErrAllEndpointsCircuitOpen = errors.New("all endpoints are circuit-open")
)

// UpstreamError 携带最后一次上游尝试的元数据，供 ReverseProxy ErrorHandler 写入诊断头。
type UpstreamError struct {
	Endpoint string
	Reason   string
	Attempts int
	Err      error
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("upstream %s failed after %d attempt(s): %v", e.Endpoint, e.Attempts, e.Err)
}

func (e *UpstreamError) Unwrap() error {
	return e.Err
}

// RetryPolicy 定义首包前重试与故障切换策略。
type RetryPolicy struct {
	Enabled          bool
	MaxRetries       int
	Backoff          time.Duration
	FirstByteTimeout time.Duration
	RetryStatusCodes map[int]struct{}
}

// DefaultRetryPolicy 返回默认重试策略（首包前最多重试 2 次，对 500/502/503/504 与传输故障自动切换实例）。
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		Enabled:          true,
		MaxRetries:       2,
		Backoff:          0,
		FirstByteTimeout: 0,
		RetryStatusCodes: map[int]struct{}{
			http.StatusInternalServerError: {},
			http.StatusBadGateway:          {},
			http.StatusServiceUnavailable:  {},
			http.StatusGatewayTimeout:      {},
		},
	}
}

// FailoverTransport 实现位于 metering.WrapTransport 内层的可容错 RoundTripper：
// 负责候选过滤、Picker 选点、被动熔断 Lease 抢占、首包前故障切换重试与响应头注入。
type FailoverTransport struct {
	Base     http.RoundTripper
	Table    *routetable.Table
	Picker   Picker
	Breaker  *CircuitBreaker
	Strategy string
	Policy   RetryPolicy
}

func (f *FailoverTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	params, ok := openai.ParamsFrom(req.Context())
	if !ok {
		return nil, errors.New("missing inference params in request context")
	}

	parentCtx := req.Context()
	maxAttempts := 1
	if f.Policy.Enabled && f.Policy.MaxRetries > 0 {
		maxAttempts = 1 + f.Policy.MaxRetries
	}
	canReplay := req.GetBody != nil || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0
	if !canReplay {
		maxAttempts = 1
	}

	tried := make(map[string]struct{}, maxAttempts)
	var (
		attempts     int
		lastErr      error
		lastStatus   int
		lastEndpoint string
		lastReason   string
	)

	for attempts < maxAttempts {
		if err := parentCtx.Err(); err != nil {
			return nil, err
		}

		decision, lease, pickErr := f.pickCandidate(params, tried, attempts == 0)
		if pickErr != nil {
			if attempts == 0 {
				return nil, pickErr
			}
			break
		}

		attempts++
		tried[decision.Endpoint] = struct{}{}
		lastEndpoint = decision.Endpoint
		lastReason = decision.Reason

		metrics.RouteDecisions.WithLabelValues(f.Strategy, decision.Reason, decision.Endpoint).Inc()
		log.Printf("route model=%s endpoint=%s reason=%s attempt=%d key=%016x",
			params.Model, decision.Endpoint, decision.Reason, attempts, params.AffinityKey)

		targetURL, err := parseTargetURL(decision.Endpoint)
		if err != nil {
			decision.ReleaseFn()
			lease.Finish(OutcomeFailure)
			lastErr = err
			if attempts < maxAttempts && f.hasMoreCandidates(params.Model, tried) {
				metrics.UpstreamRetries.WithLabelValues(params.Model, RetryReasonTransportError).Inc()
				continue
			}
			return nil, &UpstreamError{Endpoint: lastEndpoint, Reason: lastReason, Attempts: attempts, Err: lastErr}
		}

		attemptCtx := parentCtx
		cancelAttempt := func() {}
		var (
			firstByteDone atomic.Bool
			timer         *time.Timer
		)
		if f.Policy.FirstByteTimeout > 0 {
			attemptCtx, cancelAttempt = context.WithCancel(parentCtx)
			timer = time.AfterFunc(f.Policy.FirstByteTimeout, func() {
				if firstByteDone.CompareAndSwap(false, true) {
					cancelAttempt()
				}
			})
		}

		disarmTimer := func() bool {
			if timer == nil {
				return true
			}
			if firstByteDone.CompareAndSwap(false, true) {
				timer.Stop()
				return true
			}
			return false
		}

		attemptReq, err := cloneAttemptRequest(req, attemptCtx, targetURL)
		if err != nil {
			disarmTimer()
			cancelAttempt()
			decision.ReleaseFn()
			lease.Finish(OutcomeNeutral)
			return nil, err
		}

		resp, err := f.Base.RoundTrip(attemptReq)
		if err != nil {
			disarmed := disarmTimer()
			cancelAttempt()
			decision.ReleaseFn()

			if parentCtx.Err() != nil {
				lease.Finish(OutcomeNeutral)
				return nil, parentCtx.Err()
			}

			lease.Finish(OutcomeFailure)
			retryReason := RetryReasonTransportError
			if !disarmed {
				retryReason = RetryReasonTimeout
				err = fmt.Errorf("upstream first-byte timeout after %s: %w", f.Policy.FirstByteTimeout, err)
			} else if isTimeoutErr(err) {
				retryReason = RetryReasonTimeout
			}
			lastErr = err

			if attempts < maxAttempts && f.hasMoreCandidates(params.Model, tried) {
				metrics.UpstreamRetries.WithLabelValues(params.Model, retryReason).Inc()
				log.Printf("failover retry model=%s failed_endpoint=%s attempt=%d reason=%s err=%v",
					params.Model, decision.Endpoint, attempts, retryReason, err)
				if !sleepBackoff(parentCtx, f.Policy.Backoff) {
					return nil, parentCtx.Err()
				}
				continue
			}
			return nil, &UpstreamError{Endpoint: lastEndpoint, Reason: lastReason, Attempts: attempts, Err: lastErr}
		}

		// 命中可重试的 5xx 状态码：首包未发给客户端，释放当前实例后切换下一个健康副本。
		if f.isRetryableStatus(resp.StatusCode) {
			disarmed := disarmTimer()
			lease.Finish(OutcomeFailure)
			lastStatus = resp.StatusCode
			lastErr = nil

			if attempts < maxAttempts && f.hasMoreCandidates(params.Model, tried) {
				drainAndClose(resp.Body)
				cancelAttempt()
				decision.ReleaseFn()
				retryReason := RetryReasonStatus5xx
				if !disarmed {
					retryReason = RetryReasonTimeout
				}
				metrics.UpstreamRetries.WithLabelValues(params.Model, retryReason).Inc()
				log.Printf("failover retry model=%s failed_endpoint=%s attempt=%d reason=%s status=%d",
					params.Model, decision.Endpoint, attempts, retryReason, resp.StatusCode)
				if !sleepBackoff(parentCtx, f.Policy.Backoff) {
					return nil, parentCtx.Err()
				}
				continue
			}

			// 若首包定时器已抢先触发并取消了 attemptCtx，退化为错误返回；否则透传最后一次上游 5xx 响应体。
			if !disarmed {
				drainAndClose(resp.Body)
				cancelAttempt()
				decision.ReleaseFn()
				return nil, &UpstreamError{
					Endpoint: lastEndpoint,
					Reason:   lastReason,
					Attempts: attempts,
					Err:      fmt.Errorf("upstream first-byte timeout after %s", f.Policy.FirstByteTimeout),
				}
			}

			setRouteHeaders(resp.Header, decision.Endpoint, decision.Reason, attempts)
			resp.Body = newTrackedBody(resp.Body, nil, false, parentCtx, nil, func() {
				decision.ReleaseFn()
				cancelAttempt()
			})
			return resp, nil
		}

		// 非重试 4xx / 非重试 5xx：不重试；4xx 视为客户端错误不计入熔断故障。
		if resp.StatusCode >= http.StatusBadRequest {
			if !disarmTimer() {
				drainAndClose(resp.Body)
				cancelAttempt()
				decision.ReleaseFn()
				if parentCtx.Err() != nil {
					lease.Finish(OutcomeNeutral)
					return nil, parentCtx.Err()
				}
				lease.Finish(OutcomeFailure)
				lastErr = fmt.Errorf("upstream first-byte timeout after %s", f.Policy.FirstByteTimeout)
				if attempts < maxAttempts && f.hasMoreCandidates(params.Model, tried) {
					metrics.UpstreamRetries.WithLabelValues(params.Model, RetryReasonTimeout).Inc()
					if !sleepBackoff(parentCtx, f.Policy.Backoff) {
						return nil, parentCtx.Err()
					}
					continue
				}
				return nil, &UpstreamError{Endpoint: lastEndpoint, Reason: lastReason, Attempts: attempts, Err: lastErr}
			}
			if resp.StatusCode >= http.StatusInternalServerError {
				lease.Finish(OutcomeFailure)
			} else {
				lease.Finish(OutcomeNeutral)
			}
			setRouteHeaders(resp.Header, decision.Endpoint, decision.Reason, attempts)
			resp.Body = newTrackedBody(resp.Body, nil, false, parentCtx, nil, func() {
				decision.ReleaseFn()
				cancelAttempt()
			})
			return resp, nil
		}

		// 2xx / 3xx：在真正向客户端写出响应头之前预读首块数据，捕获「发头后首字节前断连/超时」场景。
		buf := make([]byte, firstChunkPeekBytes)
		n, readErr := resp.Body.Read(buf)
		disarmed := disarmTimer()

		firstByteFailed := !disarmed || (readErr != nil && readErr != io.EOF) || (n == 0 && readErr == io.EOF)
		if firstByteFailed {
			_ = resp.Body.Close()
			cancelAttempt()
			decision.ReleaseFn()

			if parentCtx.Err() != nil {
				lease.Finish(OutcomeNeutral)
				return nil, parentCtx.Err()
			}

			lease.Finish(OutcomeFailure)
			retryReason := RetryReasonFirstByteError
			switch {
			case !disarmed:
				retryReason = RetryReasonTimeout
				if readErr != nil {
					lastErr = fmt.Errorf("upstream first-byte timeout after %s: %w", f.Policy.FirstByteTimeout, readErr)
				} else {
					lastErr = fmt.Errorf("upstream first-byte timeout after %s", f.Policy.FirstByteTimeout)
				}
			case readErr == io.EOF:
				lastErr = errors.New("upstream closed response before first byte")
			default:
				lastErr = readErr
			}

			if attempts < maxAttempts && f.hasMoreCandidates(params.Model, tried) {
				metrics.UpstreamRetries.WithLabelValues(params.Model, retryReason).Inc()
				log.Printf("failover retry model=%s failed_endpoint=%s attempt=%d reason=%s err=%v",
					params.Model, decision.Endpoint, attempts, retryReason, lastErr)
				if !sleepBackoff(parentCtx, f.Policy.Backoff) {
					return nil, parentCtx.Err()
				}
				continue
			}
			return nil, &UpstreamError{Endpoint: lastEndpoint, Reason: lastReason, Attempts: attempts, Err: lastErr}
		}

		// 首包成功到达：立即解除首包定时器、确认熔断成功，将预读数据无损拼回响应流。
		lease.Finish(OutcomeSuccess)
		setRouteHeaders(resp.Header, decision.Endpoint, decision.Reason, attempts)
		ep := decision.Endpoint
		resp.Body = newTrackedBody(
			resp.Body,
			buf[:n],
			readErr == io.EOF,
			parentCtx,
			func() {
				if f.Breaker != nil {
					f.Breaker.RecordFailure(ep)
				}
			},
			func() {
				decision.ReleaseFn()
				cancelAttempt()
			},
		)
		return resp, nil
	}

	if lastErr == nil && lastStatus > 0 {
		lastErr = fmt.Errorf("upstream returned status %d and no healthy fallback remained", lastStatus)
	}
	if lastErr == nil {
		lastErr = ErrAllEndpointsCircuitOpen
	}
	return nil, &UpstreamError{Endpoint: lastEndpoint, Reason: lastReason, Attempts: attempts, Err: lastErr}
}

func (f *FailoverTransport) pickCandidate(params *openai.InferenceParams, tried map[string]struct{}, firstAttempt bool) (Decision, *BreakerLease, error) {
	allEndpoints := f.Table.Endpoints(params.Model)
	if len(allEndpoints) == 0 {
		return emptyDecision(), nil, ErrNoEndpoints
	}

	unavailable := make(map[string]struct{})
	for {
		candidates := make([]string, 0, len(allEndpoints))
		for _, ep := range allEndpoints {
			if _, ok := tried[ep]; ok {
				continue
			}
			if _, ok := unavailable[ep]; ok {
				continue
			}
			if !f.canTry(ep) {
				continue
			}
			candidates = append(candidates, ep)
		}
		if len(candidates) == 0 {
			if firstAttempt {
				metrics.CircuitBreakerRejected.WithLabelValues(params.Model).Inc()
			}
			return emptyDecision(), nil, ErrAllEndpointsCircuitOpen
		}

		decision := f.Picker.Pick(params, candidates)
		if decision.Endpoint == "" {
			decision.ReleaseFn()
			return emptyDecision(), nil, ErrNoEndpoints
		}

		lease, ok := f.acquireBreaker(decision.Endpoint)
		if !ok {
			// 高并发下半开探测名额已被其他协程抢先占用，立即归还 inflight 并在剩余候选中重新选点。
			decision.ReleaseFn()
			unavailable[decision.Endpoint] = struct{}{}
			continue
		}
		return decision, lease, nil
	}
}

func (f *FailoverTransport) hasMoreCandidates(model string, tried map[string]struct{}) bool {
	for _, ep := range f.Table.Endpoints(model) {
		if _, ok := tried[ep]; ok {
			continue
		}
		if f.canTry(ep) {
			return true
		}
	}
	return false
}

func (f *FailoverTransport) canTry(ep string) bool {
	if f.Breaker == nil {
		return true
	}
	return f.Breaker.CanTry(ep)
}

func (f *FailoverTransport) acquireBreaker(ep string) (*BreakerLease, bool) {
	if f.Breaker == nil {
		return &BreakerLease{}, true
	}
	return f.Breaker.Acquire(ep)
}

func (f *FailoverTransport) isRetryableStatus(code int) bool {
	if !f.Policy.Enabled {
		return false
	}
	_, ok := f.Policy.RetryStatusCodes[code]
	return ok
}

func setRouteHeaders(h http.Header, endpoint, reason string, attempts int) {
	h.Set("X-Maas-Endpoint", endpoint)
	h.Set("X-Maas-Route-Reason", reason)
	h.Set("X-Maas-Attempts", strconv.Itoa(attempts))
}

func drainAndClose(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, drainDiscardBytes))
	_ = rc.Close()
}

func sleepBackoff(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func isTimeoutErr(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type trackedBody struct {
	rc              io.ReadCloser
	prefix          []byte
	prefixEOF       bool
	parentCtx       context.Context
	onMidStreamErr  func()
	midStreamFailed bool
	release         func()
	closeOnce       sync.Once
}

func newTrackedBody(rc io.ReadCloser, prefix []byte, prefixEOF bool, parentCtx context.Context, onMidStreamErr, release func()) io.ReadCloser {
	return &trackedBody{
		rc:             rc,
		prefix:         prefix,
		prefixEOF:      prefixEOF,
		parentCtx:      parentCtx,
		onMidStreamErr: onMidStreamErr,
		release:        release,
	}
}

func (b *trackedBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		if len(b.prefix) == 0 && b.prefixEOF {
			return n, io.EOF
		}
		return n, nil
	}
	if b.prefixEOF {
		return 0, io.EOF
	}
	n, err := b.rc.Read(p)
	if err != nil && err != io.EOF && !b.midStreamFailed && b.onMidStreamErr != nil && b.parentCtx.Err() == nil {
		b.midStreamFailed = true
		b.onMidStreamErr()
	}
	return n, err
}

func (b *trackedBody) Close() error {
	err := b.rc.Close()
	b.closeOnce.Do(func() {
		if b.release != nil {
			b.release()
		}
	})
	return err
}
