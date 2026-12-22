package proxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mini-maas/gateway/internal/openai"
)

// 路由结果（路由算法选中的endpoint) 可通过request context传给Rewrite；
// 使用 FailoverTransport 时，目标 URL 在每次尝试内动态改写，Rewrite 仅负责透传 X-Forwarded-*。
type ctxKeyTarget struct{}

func withTarget(r *http.Request, target string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxKeyTarget{}, target))
}

func targetFrom(r *http.Request) string {
	v, _ := r.Context().Value(ctxKeyTarget{}).(string)
	return v
}

func parseTargetURL(target string) (*url.URL, error) {
	raw := target
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	targetURL, err := url.Parse(raw)
	if err != nil || targetURL.Hostname() == "" || targetURL.User != nil ||
		(targetURL.Scheme != "http" && targetURL.Scheme != "https") {
		return nil, fmt.Errorf("invalid proxy target %q", target)
	}
	return targetURL, nil
}

func cloneAttemptRequest(req *http.Request, ctx context.Context, targetURL *url.URL) (*http.Request, error) {
	attemptReq := req.Clone(ctx)
	attemptReq.URL.Scheme = targetURL.Scheme
	attemptReq.URL.Host = targetURL.Host
	attemptReq.Host = ""
	attemptReq.RequestURI = ""
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, fmt.Errorf("replay request body: %w", err)
		}
		attemptReq.Body = body
	} else {
		attemptReq.Body = req.Body
	}
	return attemptReq, nil
}

// NewReverseProxy 构造转发器
// 流式转发的生死线：不设置 WriteTimeout、保留 Flusher、FlushInterval 零值对 SSE 立即刷新。
func NewReverseProxy(transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: transport,

		// Rewrite 在转发前写上游请求
		Rewrite: func(pr *httputil.ProxyRequest) {
			if target := targetFrom(pr.In); target != "" {
				targetURL, err := parseTargetURL(target)
				if err != nil {
					log.Printf("%v", err)
					pr.Out.URL = &url.URL{}
					return
				}
				pr.SetURL(targetURL)
			}
			pr.SetXForwarded()
		},

		// ErrorHandler 在“无端点 | 全熔断 | 连不上上游 | 拷贝出错”时兜底
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
				log.Printf("proxy request canceled: %v", err)
				return
			}
			if errors.Is(err, ErrNoEndpoints) {
				model := ""
				if p, ok := openai.ParamsFrom(r.Context()); ok {
					model = p.Model
				}
				openai.WriteError(w, http.StatusNotFound, "model_not_found", "invalid_request_error",
					fmt.Sprintf("The model `%s` does not exist or you do not have access to it", model))
				return
			}
			if errors.Is(err, ErrAllEndpointsCircuitOpen) {
				w.Header().Set("X-Maas-Route-Reason", ReasonCircuitOpen)
				openai.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "server_error",
					"All upstream endpoints for this model are temporarily unavailable.")
				return
			}
			var ue *UpstreamError
			if errors.As(err, &ue) {
				if ue.Endpoint != "" {
					w.Header().Set("X-Maas-Endpoint", ue.Endpoint)
				}
				if ue.Reason != "" {
					w.Header().Set("X-Maas-Route-Reason", ue.Reason)
				}
				if ue.Attempts > 0 {
					w.Header().Set("X-Maas-Attempts", strconv.Itoa(ue.Attempts))
				}
			}
			log.Printf("proxy error: %v", err)
			openai.WriteError(w, http.StatusBadGateway, "upstream_error", "server_error", "The upstream model service is unavailable.")
		},

		// FlushInterval 零值对 text/event-stream 会立即 flush，无需显式设置
	}
}

// NewTransport 上游连接池。http.DefaultTransport 的MaxIdleConnsPerHost=2是经典网关坑：并发大于2时反复建连，P99飙升
func NewTransport() *http.Transport {
	return &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     90 * time.Second,

		// ResponseHeaderTimeout 刻意不在此层固定写死：
		// 真实 GPU 高并发排队时 TTFT 可达十余秒，由 FailoverTransport 按可配置 first_byte_timeout_ms 精确控制。
	}
}
