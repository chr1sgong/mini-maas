package main

import (
	"testing"
	"time"
)

func TestParseConfigDefaultsWhenResilienceOmitted(t *testing.T) {
	raw := []byte(`{
		"listen": ":9090",
		"metering": true,
		"routing": { "strategy": "prefix_affinity" },
		"keys": []
	}`)
	cfg, err := parseConfig(raw)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if !cfg.Resilience.Retry.Enabled || cfg.Resilience.Retry.MaxRetries != 2 || cfg.Resilience.Retry.FirstByteTimeoutMs != 0 {
		t.Fatalf("unexpected default retry config: %+v", cfg.Resilience.Retry)
	}
	if !cfg.Resilience.CircuitBreaker.Enabled ||
		cfg.Resilience.CircuitBreaker.ConsecutiveFailures != 3 ||
		cfg.Resilience.CircuitBreaker.OpenTimeoutMs != 10000 ||
		cfg.Resilience.CircuitBreaker.HalfOpenMaxProbes != 1 ||
		cfg.Resilience.CircuitBreaker.HalfOpenSuccesses != 1 {
		t.Fatalf("unexpected default circuit breaker config: %+v", cfg.Resilience.CircuitBreaker)
	}
	policy := cfg.retryPolicy()
	if len(policy.RetryStatusCodes) != 4 {
		t.Fatalf("expected 4 default retry status codes, got %v", policy.RetryStatusCodes)
	}
	cbCfg := cfg.circuitBreakerConfig()
	if cbCfg.OpenTimeout != 10*time.Second {
		t.Fatalf("open timeout = %s, want 10s", cbCfg.OpenTimeout)
	}
}

func TestParseConfigOverridesAndDisableFlags(t *testing.T) {
	raw := []byte(`{
		"resilience": {
			"retry": {
				"enabled": false,
				"max_retries": 1,
				"backoff_ms": 25,
				"first_byte_timeout_ms": 1500,
				"retry_status_codes": [502, 503]
			},
			"circuit_breaker": {
				"enabled": false
			}
		}
	}`)
	cfg, err := parseConfig(raw)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.Resilience.Retry.Enabled {
		t.Fatal("expected retry.enabled=false")
	}
	if cfg.Resilience.CircuitBreaker.Enabled {
		t.Fatal("expected circuit_breaker.enabled=false")
	}
	p := cfg.retryPolicy()
	if p.MaxRetries != 1 || p.Backoff != 25*time.Millisecond || p.FirstByteTimeout != 1500*time.Millisecond {
		t.Fatalf("unexpected retry policy: %+v", p)
	}
	if len(p.RetryStatusCodes) != 2 {
		t.Fatalf("expected 2 overridden status codes, got %v", p.RetryStatusCodes)
	}
}

func TestParseConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"negative max_retries", `{"resilience":{"retry":{"max_retries":-1}}}`},
		{"negative backoff", `{"resilience":{"retry":{"backoff_ms":-5}}}`},
		{"negative first_byte_timeout", `{"resilience":{"retry":{"first_byte_timeout_ms":-1}}}`},
		{"invalid status code", `{"resilience":{"retry":{"retry_status_codes":[200]}}}`},
		{"zero consecutive_failures", `{"resilience":{"circuit_breaker":{"enabled":true,"consecutive_failures":0}}}`},
		{"zero open_timeout", `{"resilience":{"circuit_breaker":{"enabled":true,"open_timeout_ms":0}}}`},
		{"zero half_open_max_probes", `{"resilience":{"circuit_breaker":{"enabled":true,"half_open_max_probes":0}}}`},
		{"zero half_open_successes", `{"resilience":{"circuit_breaker":{"enabled":true,"half_open_successes":0}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseConfig([]byte(tc.raw)); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}
