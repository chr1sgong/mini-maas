package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/mini-maas/gateway/internal/auth"
	"github.com/mini-maas/gateway/internal/proxy"
)

type config struct {
	Listen   string `json:"listen"`
	Metering bool   `json:"metering"` // token计量开关, 开启则需要注入include_usage, 关闭: 限流扣预算但不结算
	Defaults struct {
		MaxCompletionTokens int `json:"max_completion_tokens"` // 默认的最大完成token数
	} `json:"defaults"`
	Routing struct {
		Strategy            string `json:"strategy"`              // 路由策略: round_robin | least_inflight | prefix_affinity
		AffinityBytes       int    `json:"affinity_bytes"`        // 用于计算亲和性键的最大字节数
		MaxAffinityInflight int64  `json:"max_affinity_inflight"` // 最大亲和性并发数, 超过则降级least-inflight
	} `json:"routing"`
	Resilience resilienceConfig `json:"resilience"`
	Keys       []keyConfig      `json:"keys"`
}

type resilienceConfig struct {
	Retry          retryConfig          `json:"retry"`
	CircuitBreaker circuitBreakerConfig `json:"circuit_breaker"`
}

type retryConfig struct {
	Enabled            bool  `json:"enabled"`
	MaxRetries         int   `json:"max_retries"`
	BackoffMs          int   `json:"backoff_ms"`
	FirstByteTimeoutMs int   `json:"first_byte_timeout_ms"`
	RetryStatusCodes   []int `json:"retry_status_codes"`
}

type circuitBreakerConfig struct {
	Enabled             bool `json:"enabled"`
	ConsecutiveFailures int  `json:"consecutive_failures"`
	OpenTimeoutMs       int  `json:"open_timeout_ms"`
	HalfOpenMaxProbes   int  `json:"half_open_max_probes"`
	HalfOpenSuccesses   int  `json:"half_open_successes"`
}

type keyConfig struct {
	Key    string   `json:"key"`
	Tenant string   `json:"tenant"`
	Models []string `json:"models"`
	Quota  struct {
		QPS      float64 `json:"qps"`
		QPSBurst float64 `json:"qps_burst"`
		TPM      float64 `json:"tpm"`
	} `json:"quota"`
}

func defaultConfig() *config {
	cfg := &config{Listen: ":8080"}
	cfg.Defaults.MaxCompletionTokens = 1024
	cfg.Routing.Strategy = "round_robin"
	cfg.Routing.AffinityBytes = 256
	cfg.Routing.MaxAffinityInflight = 8
	cfg.Resilience = resilienceConfig{
		Retry: retryConfig{
			Enabled:            true,
			MaxRetries:         2,
			BackoffMs:          0,
			FirstByteTimeoutMs: 0,
			RetryStatusCodes: []int{
				http.StatusInternalServerError,
				http.StatusBadGateway,
				http.StatusServiceUnavailable,
				http.StatusGatewayTimeout,
			},
		},
		CircuitBreaker: circuitBreakerConfig{
			Enabled:             true,
			ConsecutiveFailures: 3,
			OpenTimeoutMs:       10000,
			HalfOpenMaxProbes:   1,
			HalfOpenSuccesses:   1,
		},
	}
	return cfg
}

func loadConfig(path string) (*config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return parseConfig(data)
}

func parseConfig(data []byte) (*config, error) {
	cfg := defaultConfig()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return cfg, nil
}

func (c *config) validate() error {
	r := c.Resilience.Retry
	if r.MaxRetries < 0 {
		return fmt.Errorf("resilience.retry.max_retries must be >= 0, got %d", r.MaxRetries)
	}
	if r.BackoffMs < 0 {
		return fmt.Errorf("resilience.retry.backoff_ms must be >= 0, got %d", r.BackoffMs)
	}
	if r.FirstByteTimeoutMs < 0 {
		return fmt.Errorf("resilience.retry.first_byte_timeout_ms must be >= 0, got %d", r.FirstByteTimeoutMs)
	}
	for _, code := range r.RetryStatusCodes {
		if code < 400 || code > 599 {
			return fmt.Errorf("resilience.retry.retry_status_codes contains invalid HTTP status %d", code)
		}
	}

	cb := c.Resilience.CircuitBreaker
	if cb.Enabled {
		if cb.ConsecutiveFailures <= 0 {
			return fmt.Errorf("resilience.circuit_breaker.consecutive_failures must be > 0, got %d", cb.ConsecutiveFailures)
		}
		if cb.OpenTimeoutMs <= 0 {
			return fmt.Errorf("resilience.circuit_breaker.open_timeout_ms must be > 0, got %d", cb.OpenTimeoutMs)
		}
		if cb.HalfOpenMaxProbes <= 0 {
			return fmt.Errorf("resilience.circuit_breaker.half_open_max_probes must be > 0, got %d", cb.HalfOpenMaxProbes)
		}
		if cb.HalfOpenSuccesses <= 0 {
			return fmt.Errorf("resilience.circuit_breaker.half_open_successes must be > 0, got %d", cb.HalfOpenSuccesses)
		}
	}
	return nil
}

func (c *config) retryPolicy() proxy.RetryPolicy {
	r := c.Resilience.Retry
	codes := make(map[int]struct{}, len(r.RetryStatusCodes))
	for _, code := range r.RetryStatusCodes {
		codes[code] = struct{}{}
	}
	return proxy.RetryPolicy{
		Enabled:          r.Enabled,
		MaxRetries:       r.MaxRetries,
		Backoff:          time.Duration(r.BackoffMs) * time.Millisecond,
		FirstByteTimeout: time.Duration(r.FirstByteTimeoutMs) * time.Millisecond,
		RetryStatusCodes: codes,
	}
}

func (c *config) circuitBreakerConfig() proxy.CircuitBreakerConfig {
	cb := c.Resilience.CircuitBreaker
	return proxy.CircuitBreakerConfig{
		Enabled:             cb.Enabled,
		ConsecutiveFailures: cb.ConsecutiveFailures,
		OpenTimeout:         time.Duration(cb.OpenTimeoutMs) * time.Millisecond,
		HalfOpenMaxProbes:   cb.HalfOpenMaxProbes,
		HalfOpenSuccesses:   cb.HalfOpenSuccesses,
	}
}

func (c *config) identities() map[string]*auth.Identity {
	ids := make(map[string]*auth.Identity, len(c.Keys))
	for _, k := range c.Keys {
		ids[k.Key] = &auth.Identity{
			Key:    k.Key,
			Tenant: k.Tenant,
			Models: k.Models,
			Quota: auth.Quota{
				QPS:      k.Quota.QPS,
				QPSBurst: k.Quota.QPSBurst,
				TPM:      k.Quota.TPM,
			},
		}
	}

	return ids
}
