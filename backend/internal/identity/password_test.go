package identity

import (
	"crypto/md5" //nolint:gosec // G401: 测试里生成 legacy 向量，与生产校验路径同源
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"caiwu/reconstruction/internal/platform/errs"
)

// guardedVerifier 是注入了可计数依赖的校验器，用来断言「某条路径根本不该
// 调用 bcrypt」。PH §6.2 的 T-4/T-5/T-6 只有靠计数才不是肉眼检查。
type guardedVerifier struct {
	*PasswordVerifier
	compareCalls  int
	generateCalls int
}

func newGuarded(t *testing.T, cfg PasswordCostConfig) *guardedVerifier {
	t.Helper()
	g := &guardedVerifier{}
	v, err := NewPasswordVerifier(cfg, WithPasswordDeps(PasswordDeps{
		Compare: func(_, _ []byte) error {
			g.compareCalls++
			// 假实现永远不匹配：用于「失败路径」断言，不验证真实哈希
			return bcrypt.ErrMismatchedHashAndPassword
		},
		Generate: func(_ []byte, _ int) ([]byte, error) {
			g.generateCalls++
			return []byte("$2a$04$012345678901234567890uABCDEFGHIJKLMNOPQRSTUVWXYZ012345678"), nil
		},
	}))
	if err != nil {
		t.Fatalf("NewPasswordVerifier: %v", err)
	}
	g.PasswordVerifier = v
	return g
}

// realVerifier 返回一个**会真调 bcrypt** 的校验器。
//
// cost 用 `MinCost` 而不是生产默认的 12：`-race` 会让 bcrypt 慢一个数量级，
// cost=12 时本包的若干用例叠加起来会超过 `go test` 的包级超时（实测 4 分钟
// 仍不结束）。测试关心的是**行为**（比对成功/失败、rehash 判定），
// 不是哈希强度，因此用最低 cost 即可，断言一条不变。
func realVerifier(t *testing.T) *PasswordVerifier {
	t.Helper()
	v, err := NewPasswordVerifier(PasswordCostConfig{TargetCost: bcrypt.MinCost, MaxCost: defaultMaxCost})
	if err != nil {
		t.Fatalf("NewPasswordVerifier: %v", err)
	}
	return v
}

// TestDetect 覆盖 PH §2.1 的判定表：严格、按序、互斥。
func TestDetect(t *testing.T) {
	tests := []struct {
		name   string
		stored string
		wantF  PasswordFormat
		wantC  int
	}{
		{"2y cost12", "$2y$12$95uWc05ke3grt74kDX/TqeNgnhegYYZdppVgu49VQ3dwpPG.vryEu", FormatBcrypt, 12},
		{"2a cost12", "$2a$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy", FormatBcrypt, 12},
		{"2b cost12", "$2b$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy", FormatBcrypt, 12},
		{"cost04", "$2y$04$WFM1OT0Xe4Hrq8NMjQ9gfu6p./TG/nwmz9rrCctpo3BZWY2YZKnMy", FormatBcrypt, 4},
		{"cost31 形状合法", "$2y$31$" + strings.Repeat("a", 53), FormatBcrypt, 31},
		{"legacy 小写", "###fea34f098fbb41e435e2af2d263e06d9", FormatLegacyZJMFMD5, 0},
		{"legacy 大写", "###FEA34F098FBB41E435E2AF2D263E06D9", FormatLegacyZJMFMD5, 0},
		{"2x 拒绝", "$2x$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy", FormatUnknown, 0},
		{"2Y 大写拒绝", "$2Y$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy", FormatUnknown, 0},
		{"缺 minor", "$2$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy", FormatUnknown, 0},
		{"尾部垃圾", "$2y$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLyXYZ", FormatUnknown, 0},
		{"legacy 31 hex", "###" + strings.Repeat("a", 31), FormatUnknown, 0},
		{"legacy 32 非 hex", "###" + strings.Repeat("z", 32), FormatUnknown, 0},
		{"argon2id", "$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHQ$abc", FormatUnknown, 0},
		{"明文", "secret123", FormatUnknown, 0},
		{"空串", "", FormatUnknown, 0},
		{"1MiB 随机", strings.Repeat("x", 1<<20), FormatUnknown, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, c := Detect(tc.stored)
			if f != tc.wantF || c != tc.wantC {
				t.Fatalf("Detect = (%v,%d)，期望 (%v,%d)", f, c, tc.wantF, tc.wantC)
			}
		})
	}
}

// TestVerifyBcryptVectors 覆盖 PH §6.1 的 bcrypt 固定向量。
//
// **本用例必须用生产默认 cost（12）**：它断言的是「低于目标 cost 标记 rehash」
// 这条语义（V-B1 cost10 / V-B6 cost04），把目标降到 MinCost 会让这两条
// 恰好变成「不低于目标」，断言失真。其余用例走 `realVerifier`（MinCost，
// 只为在 -race 下跑得动）。
func TestVerifyBcryptVectors(t *testing.T) {
	v, verr := NewPasswordVerifier(PasswordCostConfig{TargetCost: 12, MaxCost: defaultMaxCost})
	if verr != nil {
		t.Fatalf("NewPasswordVerifier: %v", verr)
	}
	tests := []struct {
		name       string
		stored     string
		plain      string
		wantOK     bool
		wantRehash bool
		wantReason string
	}{
		{"V-B1 cost10", "$2y$10$weoC8UMHX1qkhdpkALdY6.NlV93Mdh.VEeUD.aBmh1wfpnOHSikC2", "secret123", true, true, ""},
		{"V-B2 cost12", "$2y$12$95uWc05ke3grt74kDX/TqeNgnhegYYZdppVgu49VQ3dwpPG.vryEu", "secret123", true, false, ""},
		{"V-B3 2a 归一", "$2a$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy", "secret123", true, true, ""},
		{"V-B4 2b 归一", "$2b$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy", "secret123", true, true, ""},
		{"V-B5 口令错", "$2y$12$95uWc05ke3grt74kDX/TqeNgnhegYYZdppVgu49VQ3dwpPG.vryEu", "secret124", false, false, reasonBadPassword},
		{"V-B6 cost04", "$2y$04$WFM1OT0Xe4Hrq8NMjQ9gfu6p./TG/nwmz9rrCctpo3BZWY2YZKnMy", "secret123", true, true, ""},
		{"V-B10 NUL 严格", "$2y$10$o8V/xb6Ede0cJ6AZLZjJ.OzrLMcLzMiqk852UUQFI0ZiBkHA4Jq3K", "abc\x00def", false, false, reasonBadPassword},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := v.Verify(tc.stored, []byte(tc.plain))
			if got.OK != tc.wantOK {
				t.Fatalf("OK = %v，期望 %v（%s）", got.OK, tc.wantOK, got)
			}
			if got.NeedRehash != tc.wantRehash {
				t.Fatalf("NeedRehash = %v，期望 %v", got.NeedRehash, tc.wantRehash)
			}
			if got.Reason != tc.wantReason {
				t.Fatalf("Reason = %q，期望 %q", got.Reason, tc.wantReason)
			}
			if !got.OK && err != nil {
				t.Fatalf("口令错误不应返回 error（只有存储值不可用才返回）：%v", err)
			}
		})
	}
}

// TestVerifyLegacyVectors 覆盖 PH §6.1 的 ZJMF 固定向量。
func TestVerifyLegacyVectors(t *testing.T) {
	v := realVerifier(t)
	legacy := func(plain string) string {
		sum := md5.Sum([]byte(plain)) //nolint:gosec // G401: 生成测试向量
		return "###" + hex.EncodeToString(sum[:])
	}
	seventyTwo := strings.Repeat("a", 71) + "b"

	tests := []struct {
		name       string
		stored     string
		plain      string
		wantOK     bool
		wantRehash bool
	}{
		{"V-Z1", "###fea34f098fbb41e435e2af2d263e06d9", "legacy-old-pass", true, true},
		{"V-Z2", "###8b96165e74f1e590152303da5d89aa18", "Passw0rd!zjmf", true, true},
		{"V-Z3 UTF-8", "###05a18736d7ab7fe51ec668530c64a80c", "密码123456", true, true},
		{"V-Z4 大写 hex", "###FEA34F098FBB41E435E2AF2D263E06D9", "legacy-old-pass", true, true},
		{"V-Z5 口令错", "###fea34f098fbb41e435e2af2d263e06d9", "wrong-pass", false, false},
		{"V-Z6 72 字节 rehash", legacy(seventyTwo), seventyTwo, true, true},
		{"V-Z7 >72 不 rehash", legacy(seventyTwo + "Z"), seventyTwo + "Z", true, false},
		{"V-Z8 形状合法值不符", "###" + strings.Repeat("a", 32), "任意", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := v.Verify(tc.stored, []byte(tc.plain))
			if got.OK != tc.wantOK || got.NeedRehash != tc.wantRehash {
				t.Fatalf("got %s，期望 ok=%v rehash=%v", got, tc.wantOK, tc.wantRehash)
			}
			if err != nil {
				t.Fatalf("legacy 校验不应返回 error：%v", err)
			}
		})
	}
}

// TestVerifyUnusableStored 覆盖 PH §5.1 的畸形行：一律不可用，且必须返回
// ErrUnusableStored（供内部告警），绝不 panic、绝不 5xx 语义。
func TestVerifyUnusableStored(t *testing.T) {
	v := realVerifier(t)
	for _, stored := range []string{
		"###" + strings.Repeat("a", 31),
		"###" + strings.Repeat("z", 32),
		"$2x$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy",
		"$2Y$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy",
		"$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHQ$abc",
		"secret123",
		"$2y$10$short",
		strings.Repeat("x", 1<<20),
	} {
		got, err := v.Verify(stored, []byte("secret123"))
		if got.OK {
			t.Fatalf("畸形存储值 %q 被判为 OK", truncRunes(stored, 20))
		}
		if !errors.Is(err, ErrUnusableStored) {
			t.Fatalf("畸形存储值 %q 应返回 ErrUnusableStored，得到 %v", truncRunes(stored, 20), err)
		}
	}
}

// TestVerifyInputGuard S0：空口令与超长口令先于任何哈希被拒绝。
func TestVerifyInputGuard(t *testing.T) {
	g := newGuarded(t, DefaultPasswordCostConfig())
	stored := "###fea34f098fbb41e435e2af2d263e06d9"

	if got, err := g.Verify(stored, nil); got.OK || got.Reason != reasonEmptyInput || err != nil {
		t.Fatalf("空口令应被 S0 拒绝：%s err=%v", got, err)
	}
	long := strings.Repeat("a", maxPlaintextBytes+1)
	if got, err := g.Verify(stored, []byte(long)); got.OK || got.Reason != reasonTooLong || err != nil {
		t.Fatalf("超长口令应被 S0 拒绝：%s err=%v", got, err)
	}
	if g.compareCalls != 0 {
		t.Fatalf("S0 拒绝路径不得调用 bcrypt，实际调用 %d 次", g.compareCalls)
	}
	if _, err := g.Verify("", []byte("x")); !errors.Is(err, ErrUnusableStored) {
		t.Fatalf("空存储值应返回 ErrUnusableStored，得到 %v", err)
	}
}

// TestVerifyCostCapDoesNotCallBcrypt PH T-5：成本 31 的行必须在调用 bcrypt 之前拦住。
func TestVerifyCostCapDoesNotCallBcrypt(t *testing.T) {
	g := newGuarded(t, DefaultPasswordCostConfig())
	stored := "$2y$31$" + strings.Repeat("a", 53)
	got, err := g.Verify(stored, []byte("whatever"))
	if got.OK || got.Reason != reasonCostAboveCap {
		t.Fatalf("成本 31 应被判不可用：%s", got)
	}
	if !errors.Is(err, ErrUnusableStored) {
		t.Fatalf("应返回 ErrUnusableStored，得到 %v", err)
	}
	if g.compareCalls != 0 {
		t.Fatalf("PH T-5：成本闸必须在 bcrypt 之前，实际调用 %d 次", g.compareCalls)
	}
}

// TestVerifyUnknownDoesNotCallBcrypt PH T-4：未知格式不得调用 bcrypt。
func TestVerifyUnknownDoesNotCallBcrypt(t *testing.T) {
	g := newGuarded(t, DefaultPasswordCostConfig())
	got, gotErr := g.Verify("$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHQ$abc", []byte("x"))
	if got.OK || got.Reason != reasonFormatUnrecog {
		t.Fatalf("未知格式应被拒绝：%s", got)
	}
	if !errors.Is(gotErr, ErrUnusableStored) {
		t.Fatalf("未知格式应返回 ErrUnusableStored，得到 %v", gotErr)
	}
	if g.compareCalls != 0 {
		t.Fatalf("PH T-4：未知格式不得调用 bcrypt，实际 %d 次", g.compareCalls)
	}
}

// TestVerifyLegacyFailureEqualizesTiming PH T-6：F2 失败路径仍要付一次 bcrypt 成本。
func TestVerifyLegacyFailureEqualizesTiming(t *testing.T) {
	g := newGuarded(t, DefaultPasswordCostConfig())
	got, gotErr := g.Verify("###fea34f098fbb41e435e2af2d263e06d9", []byte("wrong"))
	if got.OK {
		t.Fatal("口令错不应 OK")
	}
	if gotErr != nil {
		t.Fatalf("口令错不应返回 error（只有存储值不可用才返回）：%v", gotErr)
	}
	if g.compareCalls != 1 {
		t.Fatalf("PH T-6：legacy 失败路径应执行 1 次 GuardHash 比对，实际 %d 次", g.compareCalls)
	}
}

// TestHashProduces2y 验证 D-1：新哈希必须是 `$2y$`，长度 60，成本等于 target。
func TestHashProduces2y(t *testing.T) {
	// 用最小成本让测试快；前缀与归一的语义与成本无关
	v, err := NewPasswordVerifier(PasswordCostConfig{TargetCost: bcrypt.MinCost, MaxCost: defaultMaxCost})
	if err != nil {
		t.Fatalf("NewPasswordVerifier: %v", err)
	}
	hash, err := v.Hash([]byte("Passw0rd!strong"))
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if !strings.HasPrefix(hash, "$2y$") {
		t.Fatalf("D-1：哈希前缀必须是 $2y$，得到 %q", hash[:4])
	}
	if len(hash) != 60 {
		t.Fatalf("bcrypt 哈希长度应为 60，得到 %d", len(hash))
	}
	if f, cost := Detect(hash); f != FormatBcrypt || cost != bcrypt.MinCost {
		t.Fatalf("生成的哈希应可被自己的闸门识别：%v cost=%d", f, cost)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte("Passw0rd!strong")); err != nil {
		// 归一化只改前缀，必须仍然可校验（PH B-1：二者算法字节完全相同）
		t.Fatalf("归一为 $2y$ 后必须仍可校验：%v", err)
	}
}

// TestHashTruncatesTo72Bytes PH §3.3：>72 字节必须截断后生成，不能报错。
func TestHashTruncatesTo72Bytes(t *testing.T) {
	v, err := NewPasswordVerifier(PasswordCostConfig{TargetCost: bcrypt.MinCost, MaxCost: defaultMaxCost})
	if err != nil {
		t.Fatalf("NewPasswordVerifier: %v", err)
	}
	base := strings.Repeat("a", 72)
	withTail := base + "XYZ"
	h1, err := v.Hash([]byte(base))
	if err != nil {
		t.Fatalf("Hash(72B): %v", err)
	}
	h2, err := v.Hash([]byte(withTail))
	if err != nil {
		t.Fatalf("Hash(75B) 不应报错（应截断）：%v", err)
	}
	verdict, verifyErr := v.Verify(h2, []byte(base))
	if verifyErr != nil || !verdict.OK {
		t.Fatalf("75 字节口令生成的哈希应可用前 72 字节校验通过：ok=%v err=%v", verdict.OK, verifyErr)
	}
	_ = h1
}

// TestValidateNewPassword 覆盖新口令策略的拒绝路径。
func TestValidateNewPassword(t *testing.T) {
	tests := []struct {
		name    string
		plain   string
		wantErr bool
	}{
		{"空", "", true},
		{"7 字符", "abcdefg", true},
		{"8 字符", "abcdefgh", false},
		{"8 个汉字", "口令口令口令口令", false},
		{"129 字符", strings.Repeat("a", 129), true},
		{"128 字符", strings.Repeat("a", 128), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateNewPassword(tc.plain)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v，期望 wantErr=%v", err, tc.wantErr)
			}
			if err != nil {
				if got := errs.As(err); got == nil || got.Code != errs.CodePLTValidationFailed {
					t.Fatalf("应返回 PLT_VALIDATION_FAILED，得到 %v", err)
				}
			}
		})
	}
}

// TestNewPasswordVerifierFailClosed 覆盖构造器的拒绝路径。
func TestNewPasswordVerifierFailClosed(t *testing.T) {
	bad := []struct {
		name string
		cfg  PasswordCostConfig
	}{
		{"target 过低", PasswordCostConfig{TargetCost: 3, MaxCost: 14}},
		{"target 高于 max", PasswordCostConfig{TargetCost: 15, MaxCost: 14}},
		{"max 超 bcrypt 上限", PasswordCostConfig{TargetCost: 12, MaxCost: bcrypt.MaxCost + 1}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewPasswordVerifier(tc.cfg); err == nil {
				t.Fatal("非法成本配置必须拒绝构造")
			}
		})
	}
	if _, err := NewPasswordVerifier(DefaultPasswordCostConfig(),
		WithPasswordDeps(PasswordDeps{Compare: bcrypt.CompareHashAndPassword})); err == nil {
		t.Fatal("Generate 为 nil 必须拒绝构造")
	}
	if _, err := NewPasswordVerifier(DefaultPasswordCostConfig(), WithPasswordClock(nil)); err == nil {
		t.Fatal("时钟为 nil 必须拒绝构造")
	}
	var nilVerifier *PasswordVerifier
	if _, err := nilVerifier.Verify("x", []byte("y")); err == nil {
		t.Fatal("nil 校验器必须返回内部错误而不是 panic")
	}
	if _, err := nilVerifier.Hash([]byte("y")); err == nil {
		t.Fatal("nil 校验器 Hash 必须返回内部错误")
	}
	nilVerifier.EqualizeTiming([]byte("y")) // 不得 panic
}

// TestPasswordAlgoConsistentWith 验证标签—内容一致性的告警口径（D-2）。
func TestPasswordAlgoConsistentWith(t *testing.T) {
	if !PasswordAlgoBcrypt.ConsistentWith(FormatBcrypt) {
		t.Fatal("bcrypt 标签 + bcrypt 内容应一致")
	}
	if PasswordAlgoBcrypt.ConsistentWith(FormatLegacyZJMFMD5) {
		t.Fatal("bcrypt 标签 + legacy 内容应报不一致")
	}
	if !PasswordAlgoLegacyZJMFMD5.ConsistentWith(FormatLegacyZJMFMD5) {
		t.Fatal("legacy 标签 + legacy 内容应一致")
	}
	if PasswordAlgo("unknown").ConsistentWith(FormatBcrypt) {
		t.Fatal("未登记的标签不得被判为一致")
	}
}

// TestPasswordFormatString 覆盖 String 的稳定标签（指标低基数标签依赖它）。
func TestPasswordFormatString(t *testing.T) {
	if FormatBcrypt.String() != "bcrypt" || FormatLegacyZJMFMD5.String() != "legacy_md5" ||
		FormatUnknown.String() != "unknown" {
		t.Fatalf("标签不稳定：%v %v %v", FormatBcrypt, FormatLegacyZJMFMD5, FormatUnknown)
	}
	if (PasswordFormat(99)).String() != "unknown" {
		t.Fatal("越界值必须归为 unknown")
	}
}

// TestTruncateForBcrypt 覆盖字节截断边界。
func TestTruncateForBcrypt(t *testing.T) {
	if got := truncateForBcrypt([]byte("short")); string(got) != "short" {
		t.Fatalf("短口令不应被改动：%q", got)
	}
	long := []byte(strings.Repeat("a", 72) + "tail")
	if got := truncateForBcrypt(long); len(got) != 72 {
		t.Fatalf(">72 字节必须截断到 72，得到 %d", len(got))
	}
}

// TestNormalizeToBcrypt2yRejectsForeignOutput 验证依赖被换掉时不会把
// 「我们认不出的哈希」写进库。
func TestNormalizeToBcrypt2yRejectsForeignOutput(t *testing.T) {
	if _, err := normalizeToBcrypt2y("$argon2id$v=19$m=1$abc"); err == nil {
		t.Fatal("非 bcrypt 输出必须拒绝")
	}
	got, err := normalizeToBcrypt2y("$2b$12$" + strings.Repeat("a", 53))
	if err != nil || !strings.HasPrefix(got, "$2y$") {
		t.Fatalf("$2b$ 应归一为 $2y$：%q err=%v", got, err)
	}
	already := "$2y$12$" + strings.Repeat("a", 53)
	if got, err := normalizeToBcrypt2y(already); err != nil || got != already {
		t.Fatalf("已是 $2y$ 时不得改动：%q err=%v", got, err)
	}
}

// TestVerdictString 保证日志里不出现哈希片段。
func TestVerdictString(t *testing.T) {
	v := Verdict{OK: true, Format: FormatBcrypt, Cost: 12, NeedRehash: false}
	s := v.String()
	if strings.Contains(s, "$2") || strings.Contains(s, "###") {
		t.Fatalf("Verdict 字符串不得包含哈希片段：%q", s)
	}
	if !strings.Contains(s, "format=bcrypt") {
		t.Fatalf("应包含格式标签：%q", s)
	}
}
