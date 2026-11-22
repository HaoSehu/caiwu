package adapter

// 短信上游网关的 HTTP 发送客户端（`sms.TestSender`）。
//
// # 为什么用通用 HTTP + 环境变量配置
//
// 各家短信网关的发送接口形状不同（字段名、鉴权方式、响应结构）。本实现
// 只覆盖最常见的形态：
//
//	POST <SMS_GATEWAY_URL>
//	鉴权：Bearer <SMS_GATEWAY_TOKEN>（可配头名）
//	请求体：{"phones":[...], "signature":"...", "content":"...", "template_code":"..."}
//	响应体：{"batch_id":"...", "accepted":N, "rejected":N}
//
// 这覆盖了大部分自建 / 标准网关。**形状不同的网关需要另写实现**——
// 与其做成「什么都能配」的映射 DSL，不如让不匹配的部署写一个 80 行的实现，
// 那比调试一个配置语言快。
//
// # 安全约束
//
//   - 令牌不打日志、不进错误（错误会进 problem 的 cause）；
//   - 响应体有大小上限（上游被攻破时不能让它撑爆内存）；
//   - 错误不回显请求体（含手机号）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"caiwu/reconstruction/internal/sms"
)

// maxSmsGatewayResponseBytes 是上游响应的大小上限。
const maxSmsGatewayResponseBytes = 1 << 20

// SMSSenderConfig 是网关配置。
type SMSSenderConfig struct {
	// URL 是发送端点（必填，http/https）。
	URL string
	// Token 是鉴权令牌（可选；为空则不发鉴权头）。
	Token string
	// AuthHeader 是承载令牌的头名（默认 `Authorization`，值前缀 `Bearer `）。
	AuthHeader string
	// Timeout 是单次请求超时；零值用 10s。
	Timeout time.Duration
}

// GatewayTestSender 实现 `sms.TestSender`。
type GatewayTestSender struct {
	url        string
	token      string
	authHeader string
	client     *http.Client
}

// NewGatewayTestSender 构造。
//
// URL 为空时返回错误——**不能降级成「假装发送成功」**：那会让用户以为
// 短信到了，而实际什么都没发。
func NewGatewayTestSender(cfg SMSSenderConfig) (*GatewayTestSender, error) {
	url := strings.TrimSpace(cfg.URL)
	if url == "" {
		return nil, errors.New("adapter: 短信网关 URL 不能为空")
	}
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return nil, fmt.Errorf("adapter: 短信网关 URL 必须是 http(s)，实际 %q", url)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	header := strings.TrimSpace(cfg.AuthHeader)
	if header == "" {
		header = "Authorization"
	}
	return &GatewayTestSender{
		url:        url,
		token:      strings.TrimSpace(cfg.Token),
		authHeader: header,
		client:     &http.Client{Timeout: timeout},
	}, nil
}

var _ sms.TestSender = (*GatewayTestSender)(nil)

// gatewaySendRequest 是发给上游的请求体。
type gatewaySendRequest struct {
	Phones       []string `json:"phones"`
	Signature    string   `json:"signature"`
	Content      string   `json:"content"`
	TemplateCode string   `json:"template_code,omitempty"`
}

// gatewaySendResponse 是上游返回。
type gatewaySendResponse struct {
	BatchID  string `json:"batch_id"`
	Accepted int    `json:"accepted"`
	Rejected int    `json:"rejected"`
	// Message 是上游的错误说明（失败时用）。
	Message string `json:"message,omitempty"`
}

// SendTest 调用上游发送。
func (s *GatewayTestSender) SendTest(ctx context.Context, in sms.TestSendRequest) (*sms.TestSendResult, error) {
	if s == nil || s.client == nil {
		return nil, errors.New("adapter: 短信网关客户端未初始化")
	}
	payload, err := json.Marshal(gatewaySendRequest{
		Phones:       in.Phones,
		Signature:    in.Signature,
		Content:      in.Content,
		TemplateCode: in.TemplateCode,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化短信请求失败: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("adapter: 构造短信请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.token != "" {
		// Bearer 前缀只在 `Authorization` 头上有意义；自定义头直接放令牌。
		if strings.EqualFold(s.authHeader, "Authorization") {
			req.Header.Set(s.authHeader, "Bearer "+s.token)
		} else {
			req.Header.Set(s.authHeader, s.token)
		}
	}

	resp, err := s.client.Do(req)
	if err != nil {
		// **不回显 URL 与令牌**：错误会进 problem 的 cause 与日志。
		return nil, fmt.Errorf("adapter: 调用短信网关失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxSmsGatewayResponseBytes))
	if readErr != nil {
		return nil, fmt.Errorf("adapter: 读取短信网关响应失败: %w", readErr)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 只带状态码与上游的 message 字段，**不带完整响应体**（可能含号码）。
		var parsed gatewaySendResponse
		msg := ""
		if json.Unmarshal(body, &parsed) == nil {
			msg = strings.TrimSpace(parsed.Message)
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("adapter: 短信网关返回 %d%s", resp.StatusCode,
			func() string {
				if msg == "" {
					return ""
				}
				return "：" + msg
			}())
	}

	var out gatewaySendResponse
	if uerr := json.Unmarshal(body, &out); uerr != nil {
		return nil, fmt.Errorf("adapter: 解析短信网关响应失败: %w", uerr)
	}
	if strings.TrimSpace(out.BatchID) == "" {
		return nil, errors.New("adapter: 短信网关未返回批次号（无法对账）")
	}
	return &sms.TestSendResult{
		ProviderBatchID: out.BatchID,
		Accepted:        out.Accepted,
		Rejected:        out.Rejected,
	}, nil
}
