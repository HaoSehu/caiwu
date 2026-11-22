package identity

// API 密钥**领域服务**的测试：生成算法、配额、归一化、错误映射。
//
// # 为什么与 HTTP 层测试分开
//
// 这里的失败点（算错 base62、配额判定反了、越权没带 user_id）与传输层
// 契约无关；混在一起会让「HTTP 200 但密钥不可用」这类问题在两个文件之间
// 反复横跳。本文件不 import net/http。
//
// # 替身的要求
//
// `memAPIKeyAdminRepo` 必须**真正执行**「按 user_id 收敛」与「Unsupported
// 三态更新」——用一个恒成功的替身会让越权用例永远通过，测试就只是装饰。

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// memAPIKeyAdminRepo 是内存仓储，按 user_id 收敛并维护自增 ID。
type memAPIKeyAdminRepo struct {
	nextID uint64
	keys   map[uint64]APIKey // id → key
	// ciphertexts 记录落库的密文，用于断言「明文没进库」。
	ciphertexts map[uint64]string

	createErr error
	// duplicateOnce 为 true 时，下一次 Create 返回「重复键」，
	// 用于验证 api_id 撞唯一索引后的重试路径。
	duplicateOnce bool
	createCalls   int

	countErr  error
	getErr    error
	updateErr error
	deleteErr error
	logsErr   error

	logs []APICallLog
}

func newMemAPIKeyAdminRepo() *memAPIKeyAdminRepo {
	return &memAPIKeyAdminRepo{
		nextID:      1,
		keys:        map[uint64]APIKey{},
		ciphertexts: map[uint64]string{},
	}
}

func (r *memAPIKeyAdminRepo) Create(_ context.Context, k APIKey, ciphertext string) (uint64, error) {
	r.createCalls++
	if r.createErr != nil {
		return 0, r.createErr
	}
	if r.duplicateOnce {
		r.duplicateOnce = false
		return 0, errTestDuplicateAPIID
	}
	id := r.nextID
	r.nextID++
	k.ID = id
	r.keys[id] = k
	r.ciphertexts[id] = ciphertext
	return id, nil
}

func (r *memAPIKeyAdminRepo) GetByIDForUser(_ context.Context, userID, keyID uint64) (APIKey, error) {
	if r.getErr != nil {
		return APIKey{}, r.getErr
	}
	k, ok := r.keys[keyID]
	if !ok || k.UserID != userID {
		return APIKey{}, ErrAPIKeyNotFound
	}
	return k, nil
}

func (r *memAPIKeyAdminRepo) Update(_ context.Context, userID, keyID uint64, patch APIKeyPatch) (int64, error) {
	if r.updateErr != nil {
		return 0, r.updateErr
	}
	k, ok := r.keys[keyID]
	if !ok || k.UserID != userID {
		return 0, nil
	}
	if patch.Name != nil {
		k.Name = *patch.Name
	}
	if patch.Scopes != nil {
		raw, _ := json.Marshal(*patch.Scopes)
		k.Scopes = raw
	}
	if patch.AllowIPs != nil {
		k.AllowedIPs = strings.Join(*patch.AllowIPs, "\n")
	}
	if patch.RateLimitPerMinute != nil {
		k.RateLimitPerMinute = uint16(*patch.RateLimitPerMinute)
	}
	if patch.ExpiresAt != nil {
		k.ExpiresAt = *patch.ExpiresAt
	}
	r.keys[keyID] = k
	return 1, nil
}

func (r *memAPIKeyAdminRepo) Delete(_ context.Context, userID, keyID uint64) (int64, error) {
	if r.deleteErr != nil {
		return 0, r.deleteErr
	}
	k, ok := r.keys[keyID]
	if !ok || k.UserID != userID {
		return 0, nil
	}
	delete(r.keys, keyID)
	delete(r.ciphertexts, keyID)
	return 1, nil
}

func (r *memAPIKeyAdminRepo) CountByUser(_ context.Context, userID uint64) (int64, error) {
	if r.countErr != nil {
		return 0, r.countErr
	}
	var n int64
	for _, k := range r.keys {
		if k.UserID == userID {
			n++
		}
	}
	return n, nil
}

func (r *memAPIKeyAdminRepo) ListCallLogs(_ context.Context, userID, keyID uint64, limit, offset int32) ([]APICallLog, int64, error) {
	if r.logsErr != nil {
		return nil, 0, r.logsErr
	}
	var mine []APICallLog
	for _, l := range r.logs {
		if l.UserID == userID && l.APIKeyID == keyID {
			mine = append(mine, l)
		}
	}
	total := int64(len(mine))
	if int(offset) >= len(mine) {
		return []APICallLog{}, total, nil
	}
	end := int(offset) + int(limit)
	if end > len(mine) {
		end = len(mine)
	}
	return mine[offset:end], total, nil
}

// errTestDuplicateAPIID 模拟 MySQL 1062（由 IsDup 回调识别）。
var errTestDuplicateAPIID = errors.New("duplicate api_id")

// testIsDup 只认 errTestDuplicateAPIID。
func testIsDup(err error) bool { return errors.Is(err, errTestDuplicateAPIID) }

// fakeCipher 是可编程加密器。
type fakeCipher struct {
	err   error
	calls []string
}

func (c *fakeCipher) Encrypt(plaintext string) (string, error) {
	c.calls = append(c.calls, plaintext)
	if c.err != nil {
		return "", c.err
	}
	// 不模拟真实加密：本文件只关心「明文有没有以密文形态落库」的边界，
	// 真实 AES 互操作在 cmd/adapter 里测。
	return "ENC(" + plaintext + ")", nil
}

// newTestAPIKeyService 构造一个使用固定时钟的服务。
func newTestAPIKeyService(t *testing.T, repo *memAPIKeyAdminRepo, cipher SecretCipher) *APIKeyService {
	t.Helper()
	if cipher == nil {
		cipher = &fakeCipher{}
	}
	s, err := NewAPIKeyService(APIKeyServiceDeps{
		Repo:   repo,
		Cipher: cipher,
		IsDup:  testIsDup,
		Clock:  func() time.Time { return nowTime() },
	})
	if err != nil {
		t.Fatalf("NewAPIKeyService: %v", err)
	}
	return s
}

// ── 构造 ────────────────────────────────────────────────────────────────

func TestNewAPIKeyServiceFailClosed(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	if _, err := NewAPIKeyService(APIKeyServiceDeps{Cipher: &fakeCipher{}, IsDup: testIsDup}); err == nil {
		t.Fatal("缺 Repo 必须拒绝")
	}
	if _, err := NewAPIKeyService(APIKeyServiceDeps{Repo: repo, IsDup: testIsDup}); err == nil {
		t.Fatal("缺 Cipher 必须拒绝（否则只能明文落库）")
	}
	if _, err := NewAPIKeyService(APIKeyServiceDeps{Repo: repo, Cipher: &fakeCipher{}}); err == nil {
		t.Fatal("缺 IsDup 必须拒绝（否则唯一冲突无法安全重试）")
	}
}

func TestAPIKeyServiceZeroValueRejects(t *testing.T) {
	var s APIKeyService
	if _, err := s.Create(context.Background(), 1, APIKeyCreateInput{Name: "k"}); err == nil {
		t.Fatal("零值服务必须拒绝 Create")
	}
	if err := s.Delete(context.Background(), 1, 1); err == nil {
		t.Fatal("零值服务必须拒绝 Delete")
	}
	if _, _, err := s.ListCallLogs(context.Background(), 1, 1, 10, 0); err == nil {
		t.Fatal("零值服务必须拒绝 ListCallLogs")
	}
}

// ── 创建 ────────────────────────────────────────────────────────────────

func TestAPIKeyServiceCreateGeneratesCredentials(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	cipher := &fakeCipher{}
	s := newTestAPIKeyService(t, repo, cipher)

	got, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: " 我的 ", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// api_id：AKID + 16 位 base62。
	if !strings.HasPrefix(got.Key.ApiID, APIKeyIDPrefix) {
		t.Fatalf("api_id 前缀不符: %q", got.Key.ApiID)
	}
	if n := len(got.Key.ApiID) - len(APIKeyIDPrefix); n != apiIDRandomLen {
		t.Fatalf("api_id 随机段长度 = %d，期望 %d", n, apiIDRandomLen)
	}
	// secret：sk_live_ + 32 位 base62。
	if !strings.HasPrefix(got.Secret, APISecretPrefix) {
		t.Fatalf("secret 前缀不符: %q", got.Secret)
	}
	if n := len(got.Secret) - len(APISecretPrefix); n != apiSecretRandomLen {
		t.Fatalf("secret 随机段长度 = %d，期望 %d", n, apiSecretRandomLen)
	}
	// base62 字符集校验（只允许 alnum）。
	for _, r := range got.Key.ApiID {
		if !isBase62(r) {
			t.Fatalf("api_id 含非 base62 字符 %q: %s", r, got.Key.ApiID)
		}
	}
	// secret_hint 是末 4 位。
	if got.Key.SecretHint != got.Secret[len(got.Secret)-4:] {
		t.Fatalf("secret_hint 不符: %q vs %q", got.Key.SecretHint, got.Secret)
	}
	// 名称去空白。
	if got.Key.Name != "我的" {
		t.Fatalf("name 未去空白: %q", got.Key.Name)
	}
	// 明文只出现在返回值，落库的是密文。
	if len(cipher.calls) != 1 || cipher.calls[0] != got.Secret {
		t.Fatalf("加密器应收到一次明文 secret：%+v", cipher.calls)
	}
	stored := repo.ciphertexts[got.Key.ID]
	if stored == got.Secret {
		t.Fatal("落库的不能是明文 secret")
	}
	if !strings.HasPrefix(stored, "ENC(") {
		t.Fatalf("落库内容应是密文，实际 %q", stored)
	}
}

// TestAPIKeyServiceCreateScopesExpandedOnlyOnce 模板展开与去重保序。
func TestAPIKeyServiceCreateScopesExpandedOnlyOnce(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)

	got, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	var scopes []string
	if err := json.Unmarshal(got.Key.Scopes, &scopes); err != nil {
		t.Fatalf("scopes 不是合法 JSON: %v", err)
	}
	want := apiKeyScopesByMode[APIKeyModeRead]
	if len(scopes) != len(want) {
		t.Fatalf("只读档应有 %d 个 scope，实际 %v", len(want), scopes)
	}
	for i := range want {
		if scopes[i] != want[i] {
			t.Fatalf("scope 顺序不符: %v vs %v", scopes, want)
		}
	}
}

// TestAPIKeyServiceCreateRetriesOnDuplicate api_id 撞唯一索引时重试。
func TestAPIKeyServiceCreateRetriesOnDuplicate(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	repo.duplicateOnce = true
	s := newTestAPIKeyService(t, repo, nil)

	if _, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead}); err != nil {
		t.Fatalf("首次冲突后应重试成功: %v", err)
	}
	if repo.createCalls != 2 {
		t.Fatalf("应尝试 2 次，实际 %d", repo.createCalls)
	}
}

// TestAPIKeyServiceCreateNonDuplicateErrorNotRetried 非唯一冲突不重试。
func TestAPIKeyServiceCreateNonDuplicateErrorNotRetried(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	repo.createErr = errors.New("column too long")
	s := newTestAPIKeyService(t, repo, nil)

	if _, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead}); err == nil {
		t.Fatal("约束错误必须暴露")
	}
	if repo.createCalls != 1 {
		t.Fatalf("非唯一冲突不得重试，实际调用 %d 次", repo.createCalls)
	}
}

// TestAPIKeyServiceCreateQuota 超过单用户上限 → 422。
func TestAPIKeyServiceCreateQuota(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)

	for i := 0; i < apiKeyDefaultMaxPerUser; i++ {
		if _, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead}); err != nil {
			t.Fatalf("第 %d 把应成功: %v", i+1, err)
		}
	}
	_, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err == nil {
		t.Fatal("超限必须拒绝")
	}
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("超限应是 PLT_VALIDATION_FAILED（422），实际 %v", err)
	}
	// 配额是**按用户**的：别的用户不受影响。
	if _, err := s.Create(context.Background(), 999, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead}); err != nil {
		t.Fatalf("其他用户不应被配额拦住: %v", err)
	}
}

// TestAPIKeyServiceCreateCipherFailure 加密失败必须拒绝（不得明文降级）。
func TestAPIKeyServiceCreateCipherFailure(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, &fakeCipher{err: errors.New("hsm down")})

	if _, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead}); err == nil {
		t.Fatal("加密失败必须拒绝")
	}
	if len(repo.keys) != 0 {
		t.Fatal("加密失败时不得落库任何行")
	}
}

// TestAPIKeyServiceCreateValidation 归一化失败一律 422。
func TestAPIKeyServiceCreateValidation(t *testing.T) {
	s := newTestAPIKeyService(t, newMemAPIKeyAdminRepo(), nil)
	ctx := context.Background()

	cases := map[string]APIKeyCreateInput{
		"空名称":      {Name: "  ", Mode: APIKeyModeRead},
		"超长名称":     {Name: strings.Repeat("a", APIKeyNameMaxRunes+1), Mode: APIKeyModeRead},
		"未知 scope": {Name: "k", Scopes: []string{"root"}},
		"无 scope":  {Name: "k"},
		"未知 mode":  {Name: "k", Mode: "admin"},
		"IP 过多":    {Name: "k", Mode: APIKeyModeRead, AllowIPs: makeIPs(apiKeyMaxAllowedIPs + 1)},
	}
	for name, in := range cases {
		if _, err := s.Create(ctx, 508, in); err == nil {
			t.Errorf("%s: 必须拒绝", name)
		}
	}
}

// TestAPIKeyServiceRateLimitClamped 限流夹到 [1, 600]，0 用默认值。
func TestAPIKeyServiceRateLimitClamped(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)
	ctx := context.Background()

	for _, tc := range []struct{ in, want int }{
		{0, apiKeyDefaultRateLimit},
		{-5, apiKeyDefaultRateLimit},
		{1, 1},
		{600, 600},
		{100000, apiKeyMaxRateLimit},
	} {
		got, err := s.Create(ctx, 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead, RateLimitPerMinute: tc.in})
		if err != nil {
			t.Fatalf("in=%d: %v", tc.in, err)
		}
		if int(got.Key.RateLimitPerMinute) != tc.want {
			t.Fatalf("in=%d 应夹到 %d，实际 %d", tc.in, tc.want, got.Key.RateLimitPerMinute)
		}
		// 清掉，避免配额拦住后续用例。
		_ = s.Delete(ctx, 508, got.Key.ID)
	}
}

// ── 更新 / 删除 / 查询 ──────────────────────────────────────────────────

func TestAPIKeyServiceUpdatePartial(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)
	ctx := context.Background()

	created, err := s.Create(ctx, 508, APIKeyCreateInput{Name: "原名", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	name := "新名"
	got, err := s.Update(ctx, 508, created.Key.ID, APIKeyPatch{Name: &name})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got.Name != "新名" {
		t.Fatalf("name 未更新: %q", got.Name)
	}
	// 未提交的字段不得被清空（尤其是 scopes）。
	var scopes []string
	if err := json.Unmarshal(got.Scopes, &scopes); err != nil || len(scopes) == 0 {
		t.Fatalf("未提交的 scopes 被清空了: %s（%v）", got.Scopes, err)
	}
}

func TestAPIKeyServiceUpdateOtherUserIs404(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)
	ctx := context.Background()

	created, err := s.Create(ctx, 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	name := "x"
	if _, err := s.Update(ctx, 999, created.Key.ID, APIKeyPatch{Name: &name}); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("他人密钥应 ErrAPIKeyNotFound，实际 %v", err)
	}
}

// TestAPIKeyServiceUpdateEmptyPatch 一个字段都没提交 → 422（不是静默成功）。
func TestAPIKeyServiceUpdateEmptyPatch(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)
	ctx := context.Background()

	created, err := s.Create(ctx, 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := s.Update(ctx, 508, created.Key.ID, APIKeyPatch{}); err == nil {
		t.Fatal("空 patch 必须拒绝")
	}
}

func TestAPIKeyServiceUpdateClearExpiresAt(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)
	ctx := context.Background()

	exp := nowTime().Add(24 * time.Hour)
	created, err := s.Create(ctx, 508, APIKeyCreateInput{
		Name: "k", Mode: APIKeyModeRead, ExpiresAt: &exp,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Key.ExpiresAt == nil {
		t.Fatal("创建时应写入过期时间")
	}

	var clear *time.Time // 内层 nil = 清空
	got, err := s.Update(ctx, 508, created.Key.ID, APIKeyPatch{ExpiresAt: &clear})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got.ExpiresAt != nil {
		t.Fatalf("清空后应为 nil，实际 %v", got.ExpiresAt)
	}
}

func TestAPIKeyServiceDeleteOtherUserIs404(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)
	ctx := context.Background()

	created, err := s.Create(ctx, 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.Delete(ctx, 999, created.Key.ID); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("他人密钥应 ErrAPIKeyNotFound，实际 %v", err)
	}
	if err := s.Delete(ctx, 508, created.Key.ID); err != nil {
		t.Fatalf("本人删除应成功: %v", err)
	}
	if err := s.Delete(ctx, 508, created.Key.ID); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("重复删除应 404，实际 %v", err)
	}
}

// TestAPIKeyServiceListCallLogsOwnership 先校验归属，再查日志。
func TestAPIKeyServiceListCallLogsOwnership(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)
	ctx := context.Background()

	created, err := s.Create(ctx, 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// 本人的日志可见。
	repo.logs = []APICallLog{
		{ID: 1, APIKeyID: created.Key.ID, UserID: 508},
		{ID: 2, APIKeyID: created.Key.ID, UserID: 999}, // 分类账本：不该被读到
	}
	items, total, err := s.ListCallLogs(ctx, 508, created.Key.ID, 10, 0)
	if err != nil {
		t.Fatalf("ListCallLogs: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].UserID != 508 {
		t.Fatalf("必须只读到本人的日志: total=%d items=%+v", total, items)
	}

	// 他人的密钥 → 404（不是空列表）。
	if _, _, err := s.ListCallLogs(ctx, 999, created.Key.ID, 10, 0); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("他人密钥应 404，实际 %v", err)
	}
}

// TestAPIKeyServiceRepoFaults 仓储故障一律 500，不得伪装成 404。
func TestAPIKeyServiceRepoFaults(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	s := newTestAPIKeyService(t, repo, nil)
	ctx := context.Background()

	created, err := s.Create(ctx, 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	repo.getErr = errors.New("db down")
	_, gerr := s.Get(ctx, 508, created.Key.ID)
	if gerr == nil || errors.Is(gerr, ErrAPIKeyNotFound) {
		t.Fatalf("查询故障不得映射成 404: %v", gerr)
	}
	if e := errs.As(gerr); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("查询故障应是 PLT_INTERNAL，实际 %v", gerr)
	}
	repo.getErr = nil

	repo.countErr = errors.New("db down")
	if _, err := s.Create(ctx, 777, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead}); err == nil {
		t.Fatal("计数故障必须拒绝创建")
	}
	repo.countErr = nil

	repo.updateErr = errors.New("db down")
	name := "x"
	if _, err := s.Update(ctx, 508, created.Key.ID, APIKeyPatch{Name: &name}); err == nil {
		t.Fatal("更新故障必须报错")
	}
	repo.updateErr = nil

	repo.deleteErr = errors.New("db down")
	if err := s.Delete(ctx, 508, created.Key.ID); err == nil {
		t.Fatal("删除故障必须报错")
	}
	repo.deleteErr = nil

	repo.logsErr = errors.New("db down")
	if _, _, err := s.ListCallLogs(ctx, 508, created.Key.ID, 10, 0); err == nil {
		t.Fatal("日志查询故障必须报错")
	}
}

// ── 归一化细节 ──────────────────────────────────────────────────────────

func TestNormalizeAPIKeyAllowedIPs(t *testing.T) {
	got, err := normalizeAPIKeyAllowedIPs([]string{"1.1.1.1,2.2.2.2", "  3.3.3.3  ", "1.1.1.1"})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	want := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3"}
	if len(got) != len(want) {
		t.Fatalf("去重后应有 %d 条，实际 %v", len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("顺序/内容不符: %v", got)
		}
	}
	// 空输入 → nil（表示不限）。
	if got, err := normalizeAPIKeyAllowedIPs(nil); err != nil || got != nil {
		t.Fatalf("空输入应返回 nil, nil，实际 %v, %v", got, err)
	}
}

// TestSecretHintASCII secret 全是 base62，末 4 位按字节取即按字符取。
func TestSecretHint(t *testing.T) {
	if got := secretHint("sk_live_ABCdef"); got != "Cdef" {
		t.Fatalf("secretHint = %q", got)
	}
	if got := secretHint("abcd"); got != "abcd" {
		t.Fatalf("短串应原样返回: %q", got)
	}
}

// TestRandomBase62RejectsBadLength 长度非正必须报错，不得返回空串当成功。
func TestRandomBase62RejectsBadLength(t *testing.T) {
	s := newTestAPIKeyService(t, newMemAPIKeyAdminRepo(), nil)
	if _, err := s.randomBase62(0); err == nil {
		t.Fatal("长度 0 必须报错")
	}
	if _, err := s.randomBase62(-1); err == nil {
		t.Fatal("负长度必须报错")
	}
}

// TestRandomBase62UsesFullAlphabet 生成的字符串应覆盖全部 62 个字符。
//
// 用 4000 个字符的样本：若实现把字符集截断（如只用了 0-9A-Z），
// 这个用例会立刻发现。
func TestRandomBase62UsesFullAlphabet(t *testing.T) {
	s := newTestAPIKeyService(t, newMemAPIKeyAdminRepo(), nil)
	got, err := s.randomBase62(4000)
	if err != nil {
		t.Fatalf("randomBase62: %v", err)
	}
	seen := map[rune]bool{}
	for _, r := range got {
		if !isBase62(r) {
			t.Fatalf("出现非 base62 字符 %q", r)
		}
		seen[r] = true
	}
	if len(seen) != 62 {
		t.Fatalf("4000 个字符只覆盖了 %d 个字符集成员（应为 62）", len(seen))
	}
}

// isBase62 报告字符是否在 base62 字符表内。
func isBase62(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')
}

// makeIPs 构造 n 条互不相同的 IP 字符串（仅用于长度校验测试）。
func makeIPs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "10.0." + strconv.Itoa(i/256) + "." + strconv.Itoa(i%256)
	}
	return out
}

// ── 审计 ────────────────────────────────────────────────────────────────

// memAudit 记录审计条目。
type memAudit struct {
	entries []AuditEntry
	err     error
}

func (m *memAudit) Record(_ context.Context, e AuditEntry) error {
	if m.err != nil {
		return m.err
	}
	m.entries = append(m.entries, e)
	return nil
}

// TestAPIKeyCreateWritesAuditWithoutSecret：创建密钥必须留痕，且审计里
// **不得出现明文 secret 或密文**——审计表长期留存，密钥材料不能进。
func TestAPIKeyCreateWritesAuditWithoutSecret(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	aud := &memAudit{}
	s, err := NewAPIKeyService(APIKeyServiceDeps{
		Repo: repo, Cipher: &fakeCipher{}, IsDup: testIsDup, Auditor: aud,
		Clock: func() time.Time { return nowTime() },
	})
	if err != nil {
		t.Fatalf("NewAPIKeyService: %v", err)
	}

	got, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if len(aud.entries) != 1 {
		t.Fatalf("应写 1 条审计，实际 %d", len(aud.entries))
	}
	e := aud.entries[0]
	if e.Action != "apikey.create" || e.TargetType != "api_key" {
		t.Fatalf("审计动作/对象错误：%+v", e)
	}
	if e.ActorID != "508" {
		t.Fatalf("操作者错误：%q", e.ActorID)
	}
	if strings.Contains(e.Detail, got.Secret) {
		t.Fatal("审计泄漏了明文 secret")
	}
	if strings.Contains(e.Detail, "cipher") {
		t.Fatal("审计提到了密文")
	}
	// api_id 是可追溯标识，应当在审计里（secret 不可恢复时靠它定位）。
	if !strings.Contains(e.Detail, got.Key.ApiID) {
		t.Fatalf("审计应含 api_id，实际 %q", e.Detail)
	}
}

// TestAPIKeyDeleteWritesAudit：删除同样留痕。
func TestAPIKeyDeleteWritesAudit(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	aud := &memAudit{}
	s, err := NewAPIKeyService(APIKeyServiceDeps{
		Repo: repo, Cipher: &fakeCipher{}, IsDup: testIsDup, Auditor: aud,
		Clock: func() time.Time { return nowTime() },
	})
	if err != nil {
		t.Fatalf("NewAPIKeyService: %v", err)
	}
	created, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	aud.entries = nil

	if err := s.Delete(context.Background(), 508, created.Key.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(aud.entries) != 1 || aud.entries[0].Action != "apikey.delete" {
		t.Fatalf("删除未留痕：%+v", aud.entries)
	}
}

// TestAPIKeyAuditFailureDoesNotBreakBusiness：审计写失败不得让创建/删除失败。
//
// 审计是旁路。若让它把已经落库的操作变成 500，用户重试会撞配额，
// 而「操作其实成功了」当场无法向用户解释。
func TestAPIKeyAuditFailureDoesNotBreakBusiness(t *testing.T) {
	repo := newMemAPIKeyAdminRepo()
	aud := &memAudit{err: errors.New("audit down")}
	s, err := NewAPIKeyService(APIKeyServiceDeps{
		Repo: repo, Cipher: &fakeCipher{}, IsDup: testIsDup, Auditor: aud,
		Clock: func() time.Time { return nowTime() },
	})
	if err != nil {
		t.Fatalf("NewAPIKeyService: %v", err)
	}

	got, err := s.Create(context.Background(), 508, APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead})
	if err != nil {
		t.Fatalf("审计失败不得让创建失败: %v", err)
	}
	if err := s.Delete(context.Background(), 508, got.Key.ID); err != nil {
		t.Fatalf("审计失败不得让删除失败: %v", err)
	}
}

// TestAPIKeyNilAuditorStillWorks：未装配审计器时业务照常，只打 WARN。
func TestAPIKeyNilAuditorStillWorks(t *testing.T) {
	s := newTestAPIKeyService(t, newMemAPIKeyAdminRepo(), nil)
	if _, err := s.Create(context.Background(), 508,
		APIKeyCreateInput{Name: "k", Mode: APIKeyModeRead}); err != nil {
		t.Fatalf("无审计器时创建必须仍可用: %v", err)
	}
}
