package billing

// 充值轮询凭证（`poll_token`）。
//
// # 为什么要凭证
//
// 前端 `useRecharge` 在拿到充值单后立即写入 sessionStorage（微信内支付会整页
// 跳走），回到页面时用同一张票据轮询状态。票据要能回答三件事：
// 「这是哪一笔」「归哪个用户」「什么时候过期」。
//
// # 为什么用 HMAC 而不是 Redis
//
// 本仓 `getRecharge` 已经**要求登录态 + 归属校验**
// （`h.client.Get(ctx, userID, paymentNo)`），票据不是唯一鉴权手段，
// 因此不需要服务端存储。用 HMAC 签名的自包含票据：
//   - 无状态，多实例天然一致（Redis 方案要保证同一 key 可读）；
//   - 篡改即失效（签名覆盖全部字段）；
//   - 过期时间在票据内，校验时不查库。
//
// 若将来把查询改成匿名入口，这里必须换成服务端存储——
// HMAC 票据一旦泄露就是长期凭据（虽然有过期时间）。
//
// # 格式
//
//	`v1.<payload_b64url>.<sig_b64url>`
//	payload = <paymentNo>\0<userID>\0<expUnix>
//	sig     = HMAC-SHA256(secret, "v1." + payload_b64url)
//
// 用 `\0` 而非 `|` 分隔：支付单号是字母数字，但用不可打印分隔符
// 可以杜绝「单号里带分隔符导致解析歧义」。

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// pollTokenVersion 是票据版本前缀（换格式时升版，旧票据自然失效）。
const pollTokenVersion = "v1"

// PollTokenTTL 是轮询凭证有效期。
//
// 与支付窗口（`PaymentSessionTTL` = 300 秒）对齐：票据过期后这笔单
// 本就该作废，继续轮询没有意义。
const PollTokenTTL = PaymentSessionTTL

// ErrPollTokenInvalid 表示票据非法、被篡改、与支付单/用户不匹配或已过期。
//
// 统一成一个哨兵而不是细分原因：细分会让调用方把错误文本回显给客户端，
// 而「签名不对」与「用户不匹配」对外应是同一个响应（不泄露存在性）。
var ErrPollTokenInvalid = errors.New("billing: 轮询凭证无效")

// PollTokenIssuer 签发与校验充值轮询票据。
type PollTokenIssuer struct {
	secret []byte
	now    func() time.Time
}

// NewPollTokenIssuer 构造。
//
// secret 不得为空：空密钥等于「任何人都能伪造票据」。
// 装配层用 `APP_KEY` 派生（与其余加密用途同一份根密钥）。
func NewPollTokenIssuer(secret []byte) (*PollTokenIssuer, error) {
	if len(secret) == 0 {
		return nil, errors.New("billing: 轮询凭证密钥不能为空")
	}
	return &PollTokenIssuer{secret: secret, now: time.Now}, nil
}

// Issue 为一次充值签发轮询票据。
func (i *PollTokenIssuer) Issue(paymentNo string, userID uint64) (token string, expiresAt time.Time, err error) {
	if i == nil || len(i.secret) == 0 {
		return "", time.Time{}, errors.New("billing: 轮询凭证签发器未初始化")
	}
	if strings.TrimSpace(paymentNo) == "" {
		return "", time.Time{}, errors.New("billing: 签发轮询凭证缺少支付单号")
	}
	// 载荷用 NUL 分隔字段，单号里出现 NUL 会让 `Verify` 切错段
	// （攻击者若能控制单号，就能构造「paymentNo 尾部 + 伪造 userID」的载荷）。
	// 服务端生成的单号是 `PY`+时间+hex，不会含 NUL；这里仍显式拒绝，
	// 因为「能签发」的前提不该依赖上游的字符集约定。
	if strings.ContainsRune(paymentNo, 0) {
		return "", time.Time{}, errors.New("billing: 支付单号不得包含 NUL 字符")
	}
	if userID == 0 {
		return "", time.Time{}, errors.New("billing: 签发轮询凭证缺少用户 ID")
	}
	expiresAt = i.now().Add(PollTokenTTL)
	payload := strings.Join([]string{
		paymentNo, strconv.FormatUint(userID, 10), strconv.FormatInt(expiresAt.Unix(), 10),
	}, "\x00")
	encoded := base64.RawURLEncoding.EncodeToString([]byte(payload))
	sig := i.sign(encoded)
	return pollTokenVersion + "." + encoded + "." + sig, expiresAt, nil
}

// Verify 校验票据并返回其绑定的支付单号与用户 ID。
//
// 校验项（任一不符都返回 `ErrPollTokenInvalid`）：
//  1. 版本前缀；
//  2. HMAC 签名（常量时间比较）；
//  3. 未过期；
//  4. 调用方传入的 paymentNo / userID 与票据一致（防「拿 A 单票据查 B 单」）。
func (i *PollTokenIssuer) Verify(token, paymentNo string, userID uint64) error {
	if i == nil || len(i.secret) == 0 {
		return fmt.Errorf("%w: 签发器未初始化", ErrPollTokenInvalid)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != pollTokenVersion {
		return ErrPollTokenInvalid
	}
	if !hmac.Equal([]byte(parts[2]), []byte(i.sign(parts[1]))) {
		return ErrPollTokenInvalid
	}
	raw, derr := base64.RawURLEncoding.DecodeString(parts[1])
	if derr != nil {
		return ErrPollTokenInvalid
	}
	fields := strings.Split(string(raw), "\x00")
	if len(fields) != 3 {
		return ErrPollTokenInvalid
	}
	tokenPaymentNo, tokenUserID, expUnix := fields[0], fields[1], fields[2]

	uid, uerr := strconv.ParseUint(tokenUserID, 10, 64)
	if uerr != nil || uid != userID {
		return ErrPollTokenInvalid
	}
	if tokenPaymentNo != paymentNo {
		return ErrPollTokenInvalid
	}
	expires, perr := strconv.ParseInt(expUnix, 10, 64)
	if perr != nil || !i.now().Before(time.Unix(expires, 0)) {
		return ErrPollTokenInvalid
	}
	return nil
}

// sign 返回签名（base64url 无填充）。
func (i *PollTokenIssuer) sign(encodedPayload string) string {
	mac := hmac.New(sha256.New, i.secret)
	mac.Write([]byte(pollTokenVersion + "." + encodedPayload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
