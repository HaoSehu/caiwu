// SMTP 邮件投递（验证码）。
//
// # 为什么不引第三方库
//
// 需求只有「发一封纯文本邮件 + PLAIN 认证 + TLS」。标准库的
// `net/smtp` 覆盖了这三件事（`SendMail` + `Auth` + `StartTLS`），
// 再引一个邮件库只为省二十行不值得——依赖越多，供应链面越大。
//
// # 三种 TLS 模式
//
//	starttls（默认，587）：先明文连接再升级。凭据只在升级之后发送。
//	implicit（465）：连接即 TLS。
//	none：**明文**。仅用于内网 relay 或本地 MailHog；prod 下配置校验会拒绝。
//
// # 失败语义
//
// 错误只说明阶段（连接/认证/发送），**不含收件人与验证码**：
// 错误会进 problem 的 cause 与 WARN 日志。
package adapter

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/config"
)

// SMTPMailer 实现 EmailCodeSender。
type SMTPMailer struct {
	host     string
	port     int
	user     string
	password string
	from     string
	// mode 是 starttls / implicit / none 之一（构造期已规范化）。
	mode string
	// timeout 是单次投递的整体超时（连接 + 认证 + DATA）。
	timeout time.Duration
}

// NewSMTPMailer 构造。
//
// 配置不完整（缺 host / from）直接拒绝：**不能降级为「假装发送成功」**——
// 用户会一直等一封永远不来的邮件。
func NewSMTPMailer(cfg config.MediaConfig) (*SMTPMailer, error) {
	host := strings.TrimSpace(cfg.SMTPHost)
	if host == "" {
		return nil, errors.New("adapter: SMTP_HOST 不能为空")
	}
	from := strings.TrimSpace(cfg.SMTPFrom)
	if from == "" {
		return nil, errors.New("adapter: SMTP_FROM 不能为空（收件人会看到这个地址）")
	}
	port := cfg.SMTPPort
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("adapter: SMTP_PORT 非法: %d", port)
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.SMTPTLS))
	switch mode {
	case "starttls", "implicit", "none":
	case "":
		mode = "starttls"
	default:
		return nil, fmt.Errorf("adapter: SMTP_TLS 必须是 starttls/implicit/none，当前 %q", cfg.SMTPTLS)
	}
	return &SMTPMailer{
		host: host, port: port,
		user: strings.TrimSpace(cfg.SMTPUser), password: cfg.SMTPPassword,
		from: from, mode: mode, timeout: 15 * time.Second,
	}, nil
}

var _ EmailCodeSender = (*SMTPMailer)(nil)

// SendCodeEmail 发送一封验证码邮件。
func (m *SMTPMailer) SendCodeEmail(ctx context.Context, to, purpose, code string) error {
	if m == nil {
		return errors.New("adapter: SMTPMailer 未初始化")
	}
	to = strings.TrimSpace(to)
	if to == "" {
		return errors.New("adapter: 收件人为空")
	}

	msg := buildCodeMail(m.from, to, purpose, code)

	// net/smtp 不支持 context；用独立 goroutine + 结果通道实现超时与取消。
	type result struct{ err error }
	done := make(chan result, 1)
	go func() {
		done <- result{err: m.send(msg, to)}
	}()
	select {
	case <-ctx.Done():
		// 请求取消：邮件可能已经发出，但调用方已不需要结果。
		// 返回 ctx 错误让上层按「投递失败」处理（挑战会被置 expired，
		// 用户重发即可）——比挂起等待 15 秒超时更符合用户预期。
		return ctx.Err()
	case r := <-done:
		return r.err
	}
}

// send 真正投递（同步）。
func (m *SMTPMailer) send(msg []byte, to string) error {
	addr := net.JoinHostPort(m.host, strconv.Itoa(m.port))

	// implicit TLS：连接即 TLS，之后仍需握手式认证。
	if m.mode == "implicit" {
		return m.sendImplicitTLS(addr, msg, to)
	}

	client, err := smtp.Dial(addr)
	if err != nil {
		return fmt.Errorf("adapter: SMTP 连接失败: %w", err)
	}
	defer func() { _ = client.Close() }()

	if m.mode == "starttls" {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return errors.New("adapter: SMTP 服务器不支持 STARTTLS（如需明文请显式配置 SMTP_TLS=none）")
		}
		if terr := client.StartTLS(&tls.Config{
			ServerName: m.host,
			MinVersion: tls.VersionTLS12,
		}); terr != nil {
			return fmt.Errorf("adapter: SMTP STARTTLS 握手失败: %w", terr)
		}
	}
	return finishSMTP(client, m.auth(), msg, to)
}

// sendImplicitTLS 处理 465（连接即 TLS）。
func (m *SMTPMailer) sendImplicitTLS(addr string, msg []byte, to string) error {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: m.timeout}, "tcp", addr,
		&tls.Config{ServerName: m.host, MinVersion: tls.VersionTLS12})
	if err != nil {
		return fmt.Errorf("adapter: SMTP TLS 连接失败: %w", err)
	}
	client, err := smtp.NewClient(conn, m.host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("adapter: SMTP 客户端初始化失败: %w", err)
	}
	defer func() { _ = client.Close() }()
	return finishSMTP(client, m.auth(), msg, to)
}

// auth 返回 PLAIN 认证器；未配用户名时不认证（内网 relay 常见）。
func (m *SMTPMailer) auth() smtp.Auth {
	if m.user == "" {
		return nil
	}
	return smtp.PlainAuth("", m.user, m.password, m.host)
}

// finishSMTP 完成「认证 → MAIL FROM → RCPT TO → DATA」并刷新退出。
func finishSMTP(c *smtp.Client, a smtp.Auth, msg []byte, to string) error {
	if a != nil {
		if ok, _ := c.Extension("AUTH"); !ok {
			return errors.New("adapter: SMTP 服务器不支持 AUTH（但配置了用户名）")
		}
		if err := c.Auth(a); err != nil {
			return fmt.Errorf("adapter: SMTP 认证失败: %w", err)
		}
	}
	if err := c.Mail(fromAddressOf(msg)); err != nil {
		return fmt.Errorf("adapter: SMTP MAIL FROM 失败: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("adapter: SMTP RCPT TO 失败: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("adapter: SMTP DATA 失败: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("adapter: SMTP 写入报文失败: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("adapter: SMTP 提交报文失败: %w", err)
	}
	// Quit 失败不影响「邮件已提交」，但返回出来便于运维看到连接异常。
	if err := c.Quit(); err != nil {
		return fmt.Errorf("adapter: SMTP QUIT 失败（邮件可能已投递）: %w", err)
	}
	return nil
}

// fromAddressOf 从已构造的报文里取 From 裸地址（MAIL FROM 需要）。
//
// 报文由 buildCodeMail 生成，From 头是第一条，格式固定为
// `From: <from>\r\n`。这里解析出 `<...>` 里的地址或裸地址。
func fromAddressOf(msg []byte) string {
	const prefix = "From: "
	s := string(msg)
	i := strings.Index(s, prefix)
	if i < 0 {
		return ""
	}
	line := s[i+len(prefix):]
	if j := strings.Index(line, "\r\n"); j >= 0 {
		line = line[:j]
	}
	if a, b := strings.Index(line, "<"), strings.LastIndex(line, ">"); a >= 0 && b > a {
		return line[a+1 : b]
	}
	return strings.TrimSpace(line)
}

// buildCodeMail 组装纯文本验证码邮件（CRLF 行尾，符合 RFC 5322）。
//
// 只用纯文本：HTML 邮件需要处理转义、内联样式与客户端兼容，
// 而验证码邮件的信息量只有「一串数字 + 有效期」。
//
// 头注入防护：to / purpose 都来自请求，但 to 已过邮箱格式校验、
// purpose 是枚举白名单，不含 CR/LF；这里仍显式去掉换行以防万一。
func buildCodeMail(from, to, purpose, code string) []byte {
	subject := fmt.Sprintf("验证码：%s", codePurposeLabel(purpose))
	var b strings.Builder
	b.WriteString("From: " + sanitizeHeader(from) + "\r\n")
	b.WriteString("To: " + sanitizeHeader(to) + "\r\n")
	b.WriteString("Subject: " + sanitizeHeader(subject) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	b.WriteString("\r\n")
	b.WriteString(fmt.Sprintf("您的%s验证码是 %s，%d 分钟内有效。\r\n",
		codePurposeLabel(purpose), code, int(verificationCodeTTL.Minutes())))
	b.WriteString("如果不是您本人操作，请忽略本邮件。\r\n")
	b.WriteString("\r\n请勿将此验证码转发给他人。\r\n")
	return []byte(b.String())
}

// sanitizeHeader 去掉头值里的 CR/LF（防头注入）。
func sanitizeHeader(v string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(v)
}
