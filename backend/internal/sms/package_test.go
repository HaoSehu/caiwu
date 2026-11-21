package sms

// 资源包只读端点的领域层与 HTTP 层单测。
//
// 重点不在「能不能返回 200」，而在几条最容易出事的边界：
//
//  1. **条数为 0 的包必须仍出现在列表里**：它是「已用完」的历史凭证，
//     不是删除。列表若按 remaining_count > 0 过滤，用户就会问
//     「我买过的包去哪了」，且无法解释消耗流水为何还在。
//  2. **过期包也在列表里**：契约说「可用性以过期时间为准」，那是排序判据，
//     不是过滤判据。过期包排在未过期之后，不是消失。
//  3. **越权 404**：他人租户的包必须与不存在的包得到同一个 404，
//     403 会泄露「这个主键存在但不是你的」；空列表则会让用户以为包丢了。
//  4. **响应不含成本价**：`unit_price_cents` 可反推平台毛利，
//     任何路径（列表 / 详情 / 流水 / 货架）都不得下发。
//  5. **条数是条数、金额是金额**：断言 JSON 里 `remaining_messages` 等
//     是整数条数，且不存在任何把条数与分混用的字段。
//
// 测试用内存替身而不是 sqlmock：本文件验证的是领域与传输层语义，
// 适配器 ↔ database/sql 的接缝由 `cmd/adapter/sms_package_test.go` 钉死。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 测试夹具
// ─────────────────────────────────────────────────────────────

// fixedNow 是测试固定时钟：排序判据「是否过期」依赖它，用真实时钟会让
// 用例在过期边界上偶发失败。
var fixedNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

const (
	testUserID      uint64 = 508
	testOtherUserID uint64 = 509
	testPackID      uint64 = 7001
	testOtherPackID uint64 = 7002
	testSKUID       uint64 = 31
)

// memPackRepo 是 ResourcePackRepository 的内存替身。
//
// 它**复刻 SQL 的过滤语义**而不是简化：
//   - ListByUser / CountByUser 只按 user_id 过滤，不看 status、不看 remaining；
//   - GetOwned 不命中时返回 ErrResourcePackNotFound（与适配器契约一致）；
//   - ListTransactions / CountTransactions 同时按 pack 与 user 过滤。
//
// 若替身把「过滤」做得比 SQL 更聪明（比如顺手隐藏 0 条数的包），
// 上面第 1 条就测不出来——测试替身的价值在于忠实，不在于方便。
type memPackRepo struct {
	packs []ResourcePack
	txs   []PackTransaction
	skus  []PackageSKU

	listErr   error
	countErr  error
	getErr    error
	txErr     error
	txCount   error
	skusErr   error
	gotNow    *time.Time
	lastLimit int32
}

func (m *memPackRepo) ListByUser(_ context.Context, userID uint64, now time.Time, limit, offset int32) ([]ResourcePack, error) {
	m.gotNow = &now
	m.lastLimit = limit
	if m.listErr != nil {
		return nil, m.listErr
	}
	owned := m.ownedPackRows(userID)
	// 排序：未过期在前，同组按 expires_at 升序，id 兜底（与 SQL 的 ORDER BY 一致）。
	unexpired := make([]ResourcePack, 0, len(owned))
	expired := make([]ResourcePack, 0)
	for _, p := range owned {
		if p.ExpiresAt.After(now) {
			unexpired = append(unexpired, p)
		} else {
			expired = append(expired, p)
		}
	}
	sortPacksByExpiry(unexpired)
	sortPacksByExpiry(expired)
	all := append(unexpired, expired...)
	return paginatePacks(all, limit, offset), nil
}

func (m *memPackRepo) CountByUser(_ context.Context, userID uint64) (int64, error) {
	if m.countErr != nil {
		return 0, m.countErr
	}
	return int64(len(m.ownedPackRows(userID))), nil
}

func (m *memPackRepo) GetOwned(_ context.Context, userID, packID uint64) (*ResourcePack, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.packs {
		if m.packs[i].ID == packID && m.packs[i].UserID == userID {
			p := m.packs[i]
			return &p, nil
		}
	}
	return nil, ErrResourcePackNotFound
}

func (m *memPackRepo) ListTransactions(_ context.Context, userID, packID uint64, limit, offset int32) ([]PackTransaction, error) {
	if m.txErr != nil {
		return nil, m.txErr
	}
	owned := make([]PackTransaction, 0)
	for _, tx := range m.txs {
		if tx.PackID == packID {
			owned = append(owned, tx)
		}
	}
	_ = userID // 替身里流水本身不带 user，归属已由 GetOwned 保证
	return paginateTxs(owned, limit, offset), nil
}

func (m *memPackRepo) CountTransactions(_ context.Context, _, packID uint64) (int64, error) {
	if m.txCount != nil {
		return 0, m.txCount
	}
	var n int64
	for _, tx := range m.txs {
		if tx.PackID == packID {
			n++
		}
	}
	return n, nil
}

func (m *memPackRepo) ListCatalog(context.Context) ([]PackageSKU, error) {
	if m.skusErr != nil {
		return nil, m.skusErr
	}
	return m.skus, nil
}

// ownedPackRows 返回该租户的包（不过滤状态与剩余条数）。
func (m *memPackRepo) ownedPackRows(userID uint64) []ResourcePack {
	out := make([]ResourcePack, 0)
	for _, p := range m.packs {
		if p.UserID == userID {
			out = append(out, p)
		}
	}
	return out
}

// sortPacksByExpiry 按 (expires_at, id) 升序。
func sortPacksByExpiry(items []ResourcePack) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0; j-- {
			if items[j].ExpiresAt.Before(items[j-1].ExpiresAt) ||
				(items[j].ExpiresAt.Equal(items[j-1].ExpiresAt) && items[j].ID < items[j-1].ID) {
				items[j], items[j-1] = items[j-1], items[j]
				continue
			}
			break
		}
	}
}

// paginatePacks 按 limit/offset 切片。
func paginatePacks(items []ResourcePack, limit, offset int32) []ResourcePack {
	start := int(offset)
	if start >= len(items) {
		return []ResourcePack{}
	}
	end := start + int(limit)
	if end > len(items) {
		end = len(items)
	}
	return items[start:end]
}

// paginateTxs 按 limit/offset 切片。
func paginateTxs(items []PackTransaction, limit, offset int32) []PackTransaction {
	start := int(offset)
	if start >= len(items) {
		return []PackTransaction{}
	}
	end := start + int(limit)
	if end > len(items) {
		end = len(items)
	}
	return items[start:end]
}

// ─────────────────────────────────────────────────────────────
// 服务层：分页与过滤
// ─────────────────────────────────────────────────────────────

// TestListOwnIncludesDepletedPack 条数为 0 的包必须出现在列表里。
//
// 契约没有「用完就隐藏」这一条；隐藏会让用户无法解释「买过的包去哪了」，
// 而消耗流水仍挂在包上（流水只增不改）。
func TestListOwnIncludesDepletedPack(t *testing.T) {
	repo := &memPackRepo{packs: []ResourcePack{
		{ID: 1, UserID: testUserID, TotalCount: 100, RemainingCount: 0, Status: "depleted",
			ExpiresAt: fixedNow.Add(48 * time.Hour), Source: "purchase"},
		{ID: 2, UserID: testUserID, TotalCount: 100, RemainingCount: 37, Status: "active",
			ExpiresAt: fixedNow.Add(24 * time.Hour), Source: "purchase"},
	}}
	svc := mustPackageService(t, repo)

	page, err := svc.ListOwn(context.Background(), testUserID, 1, 20)
	if err != nil {
		t.Fatalf("ListOwn: %v", err)
	}
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("0 条数的包必须仍在列表里：total=%d len=%d", page.Total, len(page.Items))
	}
	if page.Items[0].ID != 2 {
		t.Fatalf("未过期且更早到期的包应排第一，实际首位 ID=%d", page.Items[0].ID)
	}
}

// TestListOwnIncludesExpiredPack 过期包必须仍在列表里，且排在未过期之后。
//
// 「可用性以过期时间为准」是**排序**判据，不是过滤判据（契约原文）。
func TestListOwnIncludesExpiredPack(t *testing.T) {
	repo := &memPackRepo{packs: []ResourcePack{
		{ID: 1, UserID: testUserID, TotalCount: 10, RemainingCount: 5, Status: "expired",
			ExpiresAt: fixedNow.Add(-time.Hour)},
		{ID: 2, UserID: testUserID, TotalCount: 10, RemainingCount: 10, Status: "active",
			ExpiresAt: fixedNow.Add(time.Hour)},
	}}
	svc := mustPackageService(t, repo)

	page, err := svc.ListOwn(context.Background(), testUserID, 1, 20)
	if err != nil {
		t.Fatalf("ListOwn: %v", err)
	}
	if page.Total != 2 {
		t.Fatalf("过期包必须计入 total：期望 2，实际 %d", page.Total)
	}
	if page.Items[0].ID != 2 || page.Items[1].ID != 1 {
		t.Fatalf("未过期的应排在过期之前，实际顺序 %d,%d", page.Items[0].ID, page.Items[1].ID)
	}
}

// TestListOwnIsolatesTenants 列表只返回本租户的包。
func TestListOwnIsolatesTenants(t *testing.T) {
	repo := &memPackRepo{packs: []ResourcePack{
		{ID: 1, UserID: testUserID, ExpiresAt: fixedNow.Add(time.Hour)},
		{ID: 2, UserID: testOtherUserID, ExpiresAt: fixedNow.Add(time.Hour)},
	}}
	svc := mustPackageService(t, repo)

	page, err := svc.ListOwn(context.Background(), testUserID, 1, 20)
	if err != nil {
		t.Fatalf("ListOwn: %v", err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != 1 {
		t.Fatalf("不得返回他人租户的包：total=%d items=%+v", page.Total, page.Items)
	}
}

// TestListOwnEmptyReturnsNonNilSlice 空列表必须是非 nil 空切片（序列化为 `[]`）。
func TestListOwnEmptyReturnsNonNilSlice(t *testing.T) {
	repo := &memPackRepo{}
	svc := mustPackageService(t, repo)

	page, err := svc.ListOwn(context.Background(), testUserID, 1, 20)
	if err != nil {
		t.Fatalf("ListOwn: %v", err)
	}
	if page.Items == nil {
		t.Fatal("空结果的 Items 必须是非 nil 空切片（JSON 里是 [] 而不是 null）")
	}
	if page.Total != 0 || page.TotalPages != 0 {
		t.Fatalf("空结果的分页元数据应为零：total=%d pages=%d", page.Total, page.TotalPages)
	}
}

// TestListOwnNormalizesPaging 非法分页参数归一化而不是报错。
//
// 用户翻到越界页应看到空列表；pageSize 越上限被截断到 100。
func TestListOwnNormalizesPaging(t *testing.T) {
	packs := make([]ResourcePack, 0, 5)
	for i := 0; i < 5; i++ {
		packs = append(packs, ResourcePack{
			ID: uint64(i + 1), UserID: testUserID, ExpiresAt: fixedNow.Add(time.Hour),
		})
	}
	svc := mustPackageService(t, &memPackRepo{packs: packs})

	// pageSize 越上限 → 100
	page, err := svc.ListOwn(context.Background(), testUserID, 1, 1000)
	if err != nil {
		t.Fatalf("ListOwn: %v", err)
	}
	if page.PageSize != 100 {
		t.Fatalf("pageSize 应被截断到 100，实际 %d", page.PageSize)
	}

	// page 越界 → 空页而不是报错。offset(19000) 已 >= total(5)，
	// 因此不应触达仓储的 ListByUser。
	repo := &memPackRepo{packs: packs}
	svc = mustPackageService(t, repo)
	page, err = svc.ListOwn(context.Background(), testUserID, 1000, 20)
	if err != nil {
		t.Fatalf("越界页不应报错: %v", err)
	}
	if len(page.Items) != 0 || page.Total != 5 {
		t.Fatalf("越界页应为空列表且 total 仍为 5：len=%d total=%d", len(page.Items), page.Total)
	}
	if repo.lastLimit != 0 {
		t.Fatalf("越界页不应触达仓储（offset 已超总数），实际 limit=%d", repo.lastLimit)
	}

	// page < 1 归一为 1
	page, err = svc.ListOwn(context.Background(), testUserID, 0, 20)
	if err != nil {
		t.Fatalf("ListOwn: %v", err)
	}
	if page.Page != 1 {
		t.Fatalf("page<1 应归一为 1，实际 %d", page.Page)
	}
}

// TestListOwnRejectsZeroUser 用户 0 必须被拒绝（会命中「用户 0 的包」）。
func TestListOwnRejectsZeroUser(t *testing.T) {
	svc := mustPackageService(t, &memPackRepo{})
	if _, err := svc.ListOwn(context.Background(), 0, 1, 20); err == nil {
		t.Fatal("userID=0 必须报错")
	}
}

// TestListOwnWrapsRepoError 仓储错误必须冒泡（不得吞成空列表）。
func TestListOwnWrapsRepoError(t *testing.T) {
	boom := errors.New("db down")
	svc := mustPackageService(t, &memPackRepo{countErr: boom})

	_, err := svc.ListOwn(context.Background(), testUserID, 1, 20)
	if err == nil || !errors.Is(err, boom) {
		t.Fatalf("仓储错误必须冒泡，实际 %v", err)
	}
}

// TestListOwnPassesClockToRepo 排序用的「现在」来自注入的时钟。
func TestListOwnPassesClockToRepo(t *testing.T) {
	repo := &memPackRepo{}
	svc := mustPackageService(t, repo)

	if _, err := svc.ListOwn(context.Background(), testUserID, 1, 20); err != nil {
		t.Fatalf("ListOwn: %v", err)
	}
	_ = repo // total=0 时不会触达 ListByUser；下面用有数据的场景再验一次
	repo2 := &memPackRepo{packs: []ResourcePack{
		{ID: 1, UserID: testUserID, ExpiresAt: fixedNow.Add(time.Hour)},
	}}
	svc2 := mustPackageService(t, repo2)
	if _, err := svc2.ListOwn(context.Background(), testUserID, 1, 20); err != nil {
		t.Fatalf("ListOwn: %v", err)
	}
	if repo2.gotNow == nil || !repo2.gotNow.Equal(fixedNow) {
		t.Fatalf("仓储应收到的 now=%v，实际 %v", fixedNow, repo2.gotNow)
	}
}

// ─────────────────────────────────────────────────────────────
// 服务层：流水与归属
// ─────────────────────────────────────────────────────────────

// TestListTransactionsOtherTenantIs404 他人租户的包返回 NotFound 哨兵。
func TestListTransactionsOtherTenantIs404(t *testing.T) {
	repo := &memPackRepo{
		packs: []ResourcePack{{ID: testOtherPackID, UserID: testOtherUserID, ExpiresAt: fixedNow.Add(time.Hour)}},
		txs:   []PackTransaction{{ID: 1, PackID: testOtherPackID, DeltaCount: 10}},
	}
	svc := mustPackageService(t, repo)

	_, err := svc.ListTransactions(context.Background(), testUserID, testOtherPackID, 1, 20)
	if !errors.Is(err, ErrResourcePackNotFound) {
		t.Fatalf("他人资源包必须返回 ErrResourcePackNotFound，实际 %v", err)
	}
}

// TestListTransactionsMissingPackIs404 不存在的包返回同一个哨兵。
func TestListTransactionsMissingPackIs404(t *testing.T) {
	svc := mustPackageService(t, &memPackRepo{})
	_, err := svc.ListTransactions(context.Background(), testUserID, 424242, 1, 20)
	if !errors.Is(err, ErrResourcePackNotFound) {
		t.Fatalf("不存在的资源包必须返回 ErrResourcePackNotFound，实际 %v", err)
	}
}

// TestListTransactionsSignedDelta 断言流水保留符号（正=发放，负=消耗）。
func TestListTransactionsSignedDelta(t *testing.T) {
	repo := &memPackRepo{
		packs: []ResourcePack{{ID: testPackID, UserID: testUserID, ExpiresAt: fixedNow.Add(time.Hour)}},
		txs: []PackTransaction{
			{ID: 2, PackID: testPackID, Type: "consume", DeltaCount: -30, BalanceAfter: 70},
			{ID: 1, PackID: testPackID, Type: "grant", DeltaCount: 100, BalanceAfter: 100},
		},
	}
	svc := mustPackageService(t, repo)

	page, err := svc.ListTransactions(context.Background(), testUserID, testPackID, 1, 20)
	if err != nil {
		t.Fatalf("ListTransactions: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("期望两条流水，实际 %d", len(page.Items))
	}
	// 替身按原顺序返回（适配器契约要求倒序，此处只验符号不被加工）。
	if page.Items[0].DeltaCount != -30 {
		t.Fatalf("消耗流水必须保留负号，实际 %d", page.Items[0].DeltaCount)
	}
	if page.Items[1].DeltaCount != 100 {
		t.Fatalf("发放流水必须为正，实际 %d", page.Items[1].DeltaCount)
	}
}

// TestListTransactionsRejectsZeroIDs 0 值 ID 必须被拒绝。
func TestListTransactionsRejectsZeroIDs(t *testing.T) {
	svc := mustPackageService(t, &memPackRepo{})
	if _, err := svc.ListTransactions(context.Background(), 0, testPackID, 1, 20); err == nil {
		t.Fatal("userID=0 必须报错")
	}
	if _, err := svc.ListTransactions(context.Background(), testUserID, 0, 1, 20); err == nil {
		t.Fatal("packID=0 必须报错")
	}
}

// TestGetOwnedNilFromRepoIsNotFound 仓储返回 (nil, nil) 时服务层兜成哨兵。
//
// 适配器契约要求无行返回哨兵，但返回 nil 的实现会让 handler 解引用 panic；
// 服务层再兜一次，把「实现违约」变成可预期的 404。
func TestGetOwnedNilFromRepoIsNotFound(t *testing.T) {
	svc := mustPackageService(t, &nilPackRepo{})
	_, err := svc.GetOwned(context.Background(), testUserID, testPackID)
	if !errors.Is(err, ErrResourcePackNotFound) {
		t.Fatalf("仓储返回 nil 时必须兜成 ErrResourcePackNotFound，实际 %v", err)
	}
}

// nilPackRepo 让 GetOwned 返回 (nil, nil)，验证服务层的兜底。
type nilPackRepo struct{ memPackRepo }

func (n *nilPackRepo) GetOwned(context.Context, uint64, uint64) (*ResourcePack, error) {
	return nil, nil
}

// ─────────────────────────────────────────────────────────────
// 服务层：货架
// ─────────────────────────────────────────────────────────────

// TestCatalogEmptyIsNonNil 货架为空时返回非 nil 空切片。
func TestCatalogEmptyIsNonNil(t *testing.T) {
	svc := mustPackageService(t, &memPackRepo{})
	skus, err := svc.Catalog(context.Background())
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if skus == nil {
		t.Fatal("空货架必须返回非 nil 空切片")
	}
}

// TestCatalogWrapsRepoError 货架查询错误必须冒泡。
func TestCatalogWrapsRepoError(t *testing.T) {
	boom := errors.New("db down")
	svc := mustPackageService(t, &memPackRepo{skusErr: boom})
	if _, err := svc.Catalog(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("货架仓储错误必须冒泡，实际 %v", err)
	}
}

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestNewPackageServiceRejectsNilRepo 缺仓储必须拒绝构造。
func TestNewPackageServiceRejectsNilRepo(t *testing.T) {
	if _, err := NewPackageService(nil, nil); err == nil {
		t.Fatal("nil 仓储必须拒绝构造")
	}
}

// TestNewPackageHandlerRejectsNilDeps 任一依赖缺失都拒绝构造。
func TestNewPackageHandlerRejectsNilDeps(t *testing.T) {
	svc := mustPackageService(t, &memPackRepo{})
	if _, err := NewPackageHandler(PackageDeps{Packs: svc}); err == nil {
		t.Fatal("缺 ClaimsFrom 必须拒绝构造")
	}
	if _, err := NewPackageHandler(PackageDeps{ClaimsFrom: stubClaimsFrom}); err == nil {
		t.Fatal("缺 Packs 必须拒绝构造")
	}
	if _, err := NewPackageHandler(PackageDeps{}); err == nil {
		t.Fatal("空依赖必须拒绝构造")
	}
}

// TestNewPackageServiceDefaultsClock nil 时钟退化为 time.Now（可构造）。
func TestNewPackageServiceDefaultsClock(t *testing.T) {
	svc, err := NewPackageService(&memPackRepo{}, nil)
	if err != nil {
		t.Fatalf("nil 时钟应退化为 time.Now: %v", err)
	}
	if svc.clock == nil {
		t.Fatal("clock 不得为 nil")
	}
}

// ─────────────────────────────────────────────────────────────
// HTTP 层
// ─────────────────────────────────────────────────────────────

// testClaimsKey 是测试专用 context key，避免与生产 key 相撞。
type testClaimsKey struct{}

// ctxWithClaims 模拟 requireAuth 中间件把 claims 写入 context。
func ctxWithClaims(ctx context.Context, c *authz.Claims) context.Context {
	return context.WithValue(ctx, testClaimsKey{}, c)
}

// stubClaimsFrom 是 ClaimsFrom 的测试实现。
func stubClaimsFrom(ctx context.Context) (*authz.Claims, bool) {
	c, ok := ctx.Value(testClaimsKey{}).(*authz.Claims)
	if c == nil {
		return nil, false
	}
	return c, ok
}

// clientClaims 构造会员令牌。
func clientClaims(subject string) *authz.Claims {
	return &authz.Claims{Subject: subject, Type: authz.TypClient}
}

// newTestHandler 构造 handler 并返回路由器。
func newTestHandler(t *testing.T, repo ResourcePackRepository) *chi.Mux {
	t.Helper()
	svc, err := NewPackageService(repo, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatalf("NewPackageService: %v", err)
	}
	h, err := NewPackageHandler(PackageDeps{Packs: svc, ClaimsFrom: stubClaimsFrom})
	if err != nil {
		t.Fatalf("NewPackageHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountClient(r)
	return r
}

// doGet 发起一次带 claims 的 GET。
func doGet(t *testing.T, r http.Handler, path string, claims *authz.Claims) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if claims != nil {
		req = req.WithContext(ctxWithClaims(req.Context(), claims))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// requireProblem 断言状态码与业务错误码。
func requireProblem(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode errs.Code, why string) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("%s：Content-Type 应为 application/problem+json，实际 %q（body=%s）",
			why, ct, rec.Body.String())
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("%s：解析 problem+json 失败: %v（body=%s）", why, err, rec.Body.String())
	}
	if rec.Code != wantStatus || p.Status != wantStatus {
		t.Fatalf("%s：期望 HTTP %d，实际 %d（problem.status=%d, code=%s）",
			why, wantStatus, rec.Code, p.Status, p.Code)
	}
	if p.Code != wantCode {
		t.Fatalf("%s：期望错误码 %s，实际 %s（detail=%s）", why, wantCode, p.Code, p.Detail)
	}
}

// TestHandlerRequiresClaims 缺 claims 必须 401。
func TestHandlerRequiresClaims(t *testing.T) {
	r := newTestHandler(t, &memPackRepo{})
	for _, path := range []string{
		"/client/sms/packages",
		"/client/sms/packages/catalog",
		"/client/sms/packages/7001/transactions",
	} {
		rec := doGet(t, r, path, nil)
		requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, path+" 匿名访问")
	}
}

// TestHandlerRejectsAdminToken admin 令牌不得当 client 令牌用。
func TestHandlerRejectsAdminToken(t *testing.T) {
	r := newTestHandler(t, &memPackRepo{})
	admin := &authz.Claims{Subject: "1", Type: authz.TypAdmin}
	rec := doGet(t, r, "/client/sms/packages", admin)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "admin 令牌访问会员端")
}

// TestHandlerRejectsBadSubject 空主体按「未认证」、非数字主体按「无权」处理。
//
// 两者语义不同：空 sub 说明令牌本身没带主体（401，等同未登录）；
// 有 sub 但不是合法用户 ID 说明令牌内容不可信（403，已认证但无权）。
// 共同点是**绝不 fallback 到 0**——0 会命中「用户 0 的资源包」。
func TestHandlerRejectsBadSubject(t *testing.T) {
	r := newTestHandler(t, &memPackRepo{})

	rec := doGet(t, r, "/client/sms/packages", clientClaims(""))
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "空主体")

	for _, sub := range []string{"abc", "0", "-1"} {
		rec := doGet(t, r, "/client/sms/packages", clientClaims(sub))
		requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "非法主体 "+sub)
	}
}

// TestHandlerListPackagesShape 列表响应形状：信封 + 分页元数据 + links。
func TestHandlerListPackagesShape(t *testing.T) {
	repo := &memPackRepo{packs: []ResourcePack{
		{
			ID: testPackID, UserID: testUserID, PackageNo: "PK-7001", SkuID: &[]uint64{testSKUID}[0],
			Name: "1000 条包", Source: "purchase", TotalCount: 1000, UsedCount: 400,
			RemainingCount: 600, Status: "active",
			EffectiveAt: fixedNow.Add(-24 * time.Hour), ExpiresAt: fixedNow.Add(30 * 24 * time.Hour),
		},
	}}
	r := newTestHandler(t, repo)

	rec := doGet(t, r, "/client/sms/packages?page=1&page_size=10", clientClaims(strconv.FormatUint(testUserID, 10)))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}

	var body struct {
		Code int `json:"code"`
		Data struct {
			List       []map[string]any `json:"list"`
			Total      int              `json:"total"`
			Page       int              `json:"page"`
			PageSize   int              `json:"page_size"`
			TotalPages int              `json:"total_pages"`
		} `json:"data"`
		Links map[string]any `json:"links"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if body.Code != 0 {
		t.Fatalf("成功信封 code 必须为 0，实际 %d", body.Code)
	}
	if len(body.Data.List) != 1 || body.Data.Total != 1 || body.Data.Page != 1 {
		t.Fatalf("分页元数据错误: %+v", body.Data)
	}
	if body.Links == nil || body.Links["self"] == nil {
		t.Fatalf("分页响应必须带 links.self，实际 %+v", body.Links)
	}

	item := body.Data.List[0]
	// ID 是对外字符串
	if item["id"] != strconv.FormatUint(testPackID, 10) {
		t.Fatalf("id 必须是对外字符串，实际 %v", item["id"])
	}
	// 条数是整数，且字段名是 messages 而不是 cents
	if item["total_messages"] != float64(1000) {
		t.Fatalf("total_messages 应为 1000，实际 %v", item["total_messages"])
	}
	if item["remaining_messages"] != float64(600) {
		t.Fatalf("remaining_messages 应为 600，实际 %v", item["remaining_messages"])
	}
	if item["source"] != "purchase" {
		t.Fatalf("source 应为 purchase，实际 %v", item["source"])
	}
}

// TestHandlerListPackagesHasNoCostFields 响应不得含任何成本/内部字段。
//
// `unit_price_cents` 可由售价与条数反推平台毛利；`user_id` / `status` /
// `used_count` / `package_no` / `invoice_id` 不在契约里，也不得出现。
func TestHandlerListPackagesHasNoCostFields(t *testing.T) {
	repo := &memPackRepo{packs: []ResourcePack{{
		ID: testPackID, UserID: testUserID, PackageNo: "PK-7001", Name: "x",
		TotalCount: 100, UsedCount: 10, RemainingCount: 90,
		Status:    "active",
		ExpiresAt: fixedNow.Add(time.Hour),
	}}}
	r := newTestHandler(t, repo)

	rec := doGet(t, r, "/client/sms/packages", clientClaims(strconv.FormatUint(testUserID, 10)))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	raw := rec.Body.String()

	var envelope struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(envelope.Data.List) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(envelope.Data.List))
	}

	forbiddenKeys := []string{
		"unit_price_cents", "cost_cents", "cost", "user_id",
		"package_no", "status", "used_count", "invoice_id", "remark", "updated_at",
	}
	item := envelope.Data.List[0]
	for _, k := range forbiddenKeys {
		if _, ok := item[k]; ok {
			t.Fatalf("响应不得含内部/成本字段 %q（item=%v）", k, item)
		}
	}
	if strings.Contains(raw, "unit_price_cents") || strings.Contains(raw, "cost") {
		t.Fatalf("响应体不得出现成本字段字样：%s", raw)
	}
}

// TestHandlerListPackagesIncludesZeroRemaining 端到端确认 0 条数的包不被隐藏。
func TestHandlerListPackagesIncludesZeroRemaining(t *testing.T) {
	repo := &memPackRepo{packs: []ResourcePack{{
		ID: testPackID, UserID: testUserID, Name: "用完的包",
		TotalCount: 100, UsedCount: 100, RemainingCount: 0, Status: "depleted",
		ExpiresAt: fixedNow.Add(time.Hour),
	}}}
	r := newTestHandler(t, repo)

	rec := doGet(t, r, "/client/sms/packages", clientClaims(strconv.FormatUint(testUserID, 10)))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	var body struct {
		Data struct {
			List  []map[string]any `json:"list"`
			Total int              `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if body.Data.Total != 1 || len(body.Data.List) != 1 {
		t.Fatalf("0 条数的包必须出现在列表里：total=%d len=%d", body.Data.Total, len(body.Data.List))
	}
	if body.Data.List[0]["remaining_messages"] != float64(0) {
		t.Fatalf("remaining_messages 应为 0，实际 %v", body.Data.List[0]["remaining_messages"])
	}
}

// TestHandlerTransactionsOtherTenant404 他人资源包流水必须 404（不是 403、不是空列表）。
func TestHandlerTransactionsOtherTenant404(t *testing.T) {
	repo := &memPackRepo{
		packs: []ResourcePack{{ID: testOtherPackID, UserID: testOtherUserID, ExpiresAt: fixedNow.Add(time.Hour)}},
		txs:   []PackTransaction{{ID: 1, PackID: testOtherPackID, DeltaCount: 100}},
	}
	r := newTestHandler(t, repo)

	path := fmt.Sprintf("/client/sms/packages/%d/transactions", testOtherPackID)
	rec := doGet(t, r, path, clientClaims(strconv.FormatUint(testUserID, 10)))
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "他人资源包流水")
}

// TestHandlerTransactionsMissingPack404 不存在的包同样 404。
func TestHandlerTransactionsMissingPack404(t *testing.T) {
	r := newTestHandler(t, &memPackRepo{})
	rec := doGet(t, r, "/client/sms/packages/99999/transactions",
		clientClaims(strconv.FormatUint(testUserID, 10)))
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "不存在的资源包")
}

// TestHandlerTransactionsBadIDIs422 非正整数 ID 是 422。
func TestHandlerTransactionsBadIDIs422(t *testing.T) {
	r := newTestHandler(t, &memPackRepo{})
	for _, id := range []string{"abc", "0", "-1"} {
		rec := doGet(t, r, "/client/sms/packages/"+id+"/transactions",
			clientClaims(strconv.FormatUint(testUserID, 10)))
		requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "非法 ID "+id)
	}
}

// TestHandlerTransactionsShape 流水响应：符号、快照、source_id 可空。
func TestHandlerTransactionsShape(t *testing.T) {
	msgID := uint64(9001)
	repo := &memPackRepo{
		packs: []ResourcePack{{ID: testPackID, UserID: testUserID, ExpiresAt: fixedNow.Add(time.Hour)}},
		txs: []PackTransaction{
			{ID: 2, PackID: testPackID, Type: "consume", DeltaCount: -5, BalanceAfter: 95,
				SourceID: &msgID, CreatedAt: fixedNow},
			{ID: 1, PackID: testPackID, Type: "grant", DeltaCount: 100, BalanceAfter: 100,
				CreatedAt: fixedNow.Add(-time.Hour)},
		},
	}
	r := newTestHandler(t, repo)

	path := fmt.Sprintf("/client/sms/packages/%d/transactions", testPackID)
	rec := doGet(t, r, path, clientClaims(strconv.FormatUint(testUserID, 10)))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}

	var body struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(body.Data.List) != 2 {
		t.Fatalf("期望 2 条流水，实际 %d", len(body.Data.List))
	}
	consume := body.Data.List[0]
	if consume["delta_messages"] != float64(-5) {
		t.Fatalf("消耗流水 delta_messages 必须为 -5，实际 %v", consume["delta_messages"])
	}
	if consume["balance_after"] != float64(95) {
		t.Fatalf("balance_after 应为 95，实际 %v", consume["balance_after"])
	}
	if consume["source_id"] != strconv.FormatUint(msgID, 10) {
		t.Fatalf("source_id 应为字符串 %d，实际 %v", msgID, consume["source_id"])
	}
	grant := body.Data.List[1]
	if grant["source_id"] != nil {
		t.Fatalf("非发送类流水的 source_id 必须为 null，实际 %v", grant["source_id"])
	}
}

// TestHandlerTransactionsHasNoCostFields 流水响应不得含内部字段。
func TestHandlerTransactionsHasNoCostFields(t *testing.T) {
	repo := &memPackRepo{
		packs: []ResourcePack{{ID: testPackID, UserID: testUserID, ExpiresAt: fixedNow.Add(time.Hour)}},
		txs: []PackTransaction{{
			ID: 1, PackID: testPackID, Type: "grant", DeltaCount: 100, BalanceAfter: 100,
			CreatedAt: fixedNow,
		}},
	}
	r := newTestHandler(t, repo)

	path := fmt.Sprintf("/client/sms/packages/%d/transactions", testPackID)
	rec := doGet(t, r, path, clientClaims(strconv.FormatUint(testUserID, 10)))
	raw := rec.Body.String()
	for _, bad := range []string{"user_id", "operator_id", "operator_type", "unit_price_cents", "remark"} {
		if strings.Contains(raw, `"`+bad+`"`) {
			t.Fatalf("流水响应不得含内部字段 %q：%s", bad, raw)
		}
	}
}

// TestHandlerCatalogShape 货架响应：{data: [...]}，字段为条数与售价（分）。
func TestHandlerCatalogShape(t *testing.T) {
	repo := &memPackRepo{skus: []PackageSKU{
		{ID: 31, Code: "sms_1k", Name: "1000 条包", Messages: 1000, PriceCents: 5000,
			ValidityDays: 365, Enabled: true, SortOrder: 1, Description: "运营说明"},
	}}
	r := newTestHandler(t, repo)

	rec := doGet(t, r, "/client/sms/packages/catalog", clientClaims(strconv.FormatUint(testUserID, 10)))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}

	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(body.Data) != 1 {
		t.Fatalf("期望 1 个规格，实际 %d", len(body.Data))
	}
	sku := body.Data[0]
	if sku["messages"] != float64(1000) {
		t.Fatalf("messages 应为 1000 条，实际 %v", sku["messages"])
	}
	if sku["price_cents"] != float64(5000) {
		t.Fatalf("price_cents 应为 5000 分，实际 %v", sku["price_cents"])
	}
	if sku["validity_days"] != float64(365) {
		t.Fatalf("validity_days 应为 365，实际 %v", sku["validity_days"])
	}
	if sku["enabled"] != true {
		t.Fatalf("enabled 应为 true，实际 %v", sku["enabled"])
	}
}

// TestHandlerCatalogHasNoCostFields 货架不得下发成本/内部字段。
//
// 库表只有售价 `price_cents`；按条折算的单价（price/count）与 code、
// description、sort_order 都是运营内部口径，不得出现在会员端。
func TestHandlerCatalogHasNoCostFields(t *testing.T) {
	repo := &memPackRepo{skus: []PackageSKU{
		{ID: 31, Code: "sms_1k", Name: "1000 条包", Messages: 1000, PriceCents: 5000,
			ValidityDays: 365, Enabled: true, SortOrder: 1, Description: "运营说明"},
	}}
	r := newTestHandler(t, repo)

	rec := doGet(t, r, "/client/sms/packages/catalog", clientClaims(strconv.FormatUint(testUserID, 10)))
	raw := rec.Body.String()
	// 注意不能断言 `"code"`：成功信封本身就有顶层 code 字段。
	// 这里断言的是**货架项**的字段，用带引号的完整键名并在 data 段内判。
	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v（body=%s）", err, raw)
	}
	if len(body.Data) != 1 {
		t.Fatalf("期望 1 个规格，实际 %d（body=%s）", len(body.Data), raw)
	}
	sku := body.Data[0]
	for _, bad := range []string{
		"cost_cents", "cost", "unit_price_cents", "description", "sort_order", "code",
	} {
		if _, ok := sku[bad]; ok {
			t.Fatalf("货架项不得含内部字段 %q：%v", bad, sku)
		}
	}
	// 按条折算的单价绝不能被算出并下发（5000/1000=5 分/条）。
	if _, ok := sku["unit_price_cents"]; ok {
		t.Fatalf("不得在货架里出现按条折算单价：%v", sku)
	}
}

// TestHandlerListPackagesVMError500 仓储故障归一为 500 且不外泄细节。
func TestHandlerListPackagesVMError500(t *testing.T) {
	repo := &memPackRepo{countErr: errors.New("连接池耗尽：secret-dsn")}
	r := newTestHandler(t, repo)

	rec := doGet(t, r, "/client/sms/packages", clientClaims(strconv.FormatUint(testUserID, 10)))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障")
	if strings.Contains(rec.Body.String(), "secret-dsn") {
		t.Fatalf("内部错误原因不得外泄：%s", rec.Body.String())
	}
}

// TestHandlerPagingRejectsBadPageSize page_size 越界在传输层就是 422。
func TestHandlerPagingRejectsBadPageSize(t *testing.T) {
	r := newTestHandler(t, &memPackRepo{})
	rec := doGet(t, r, "/client/sms/packages?page_size=1000",
		clientClaims(strconv.FormatUint(testUserID, 10)))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "page_size 越界")
}

// TestHandlerCatalogRouteNotShadowedByTransactionsPath 静态段 catalog 不得被
// `/packages/{id}/transactions` 误捕（chi radix 树按段匹配，但顺序仍需证明）。
func TestHandlerCatalogRouteNotShadowedByTransactionsPath(t *testing.T) {
	repo := &memPackRepo{skus: []PackageSKU{{ID: 1, Name: "包", Messages: 10, PriceCents: 100}}}
	r := newTestHandler(t, repo)

	rec := doGet(t, r, "/client/sms/packages/catalog", clientClaims(strconv.FormatUint(testUserID, 10)))
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog 必须命中货架 handler，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(body.Data) != 1 {
		t.Fatalf("应命中货架响应（data 是数组），实际 %s", rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 映射单元测试
// ─────────────────────────────────────────────────────────────

// TestPackTransactionTypeCode 库类型 → 契约闭集枚举的映射。
func TestPackTransactionTypeCode(t *testing.T) {
	cases := []struct {
		dbType string
		delta  int64
		want   string
		why    string
	}{
		{"grant", 100, "grant", "发放原样"},
		{"consume", -5, "consume", "消耗原样"},
		{"revoke", -100, "revoke", "回收原样"},
		{"expire", -20, "expire", "过期原样"},
		{"restore", 5, "compensate", "恢复折叠为补偿"},
		{"adjust", 10, "grant", "正调整归入发放"},
		{"adjust", -10, "revoke", "负调整归入收回"},
		{"mystery", 1, "mystery", "契约外历史值原样透传"},
	}
	for _, c := range cases {
		if got := packTransactionTypeCode(c.dbType, c.delta); got != c.want {
			t.Fatalf("%s：期望 %q，实际 %q", c.why, c.want, got)
		}
	}
}

// TestPackageSourceCode 库来源 → 契约枚举。
func TestPackageSourceCode(t *testing.T) {
	if packageSourceCode("purchase") != "purchase" {
		t.Fatal("purchase 应原样")
	}
	if packageSourceCode("admin_grant") != "grant" {
		t.Fatal("admin_grant 应映射为契约的 grant")
	}
	if packageSourceCode("compensation") != "compensation" {
		t.Fatal("compensation 应原样")
	}
}

// TestPackagePagingHelpers 分页工具函数的边界。
func TestPackagePagingHelpers(t *testing.T) {
	if p, s := normalizePackPaging(0, 0); p != 1 || s != defaultPackPageSize {
		t.Fatalf("零值分页应归一为 (1, %d)，实际 (%d, %d)", defaultPackPageSize, p, s)
	}
	if p, s := normalizePackPaging(-5, 1000); p != 1 || s != maxPackPageSize {
		t.Fatalf("负页/超大页应归一为 (1, %d)，实际 (%d, %d)", maxPackPageSize, p, s)
	}
	if got := packTotalPages(0, 20); got != 0 {
		t.Fatalf("total=0 的页数应为 0，实际 %d", got)
	}
	if got := packTotalPages(41, 20); got != 3 {
		t.Fatalf("41/20 应为 3 页，实际 %d", got)
	}
}

// TestPackageClampInt32 夹持不会回绕成负数。
func TestPackageClampInt32(t *testing.T) {
	if got := packageClampInt32(-1); got != 1 {
		t.Fatalf("负数应夹到 1，实际 %d", got)
	}
	if got := packageClampInt32(5); got != 5 {
		t.Fatalf("正常值应原样，实际 %d", got)
	}
	// 超过 int32 上限的值必须饱和而不是回绕
	if got := packageClampInt32(1 << 40); got <= 0 {
		t.Fatalf("超大值应饱和到最大正 int32，实际 %d", got)
	}
}

// TestPackageSafeInt 负数归零、超大饱和。
func TestPackageSafeInt(t *testing.T) {
	if got := packageSafeInt(-3); got != 0 {
		t.Fatalf("负数应归零，实际 %d", got)
	}
	if got := packageSafeInt(7); got != 7 {
		t.Fatalf("正常值应原样，实际 %d", got)
	}
}

// ─────────────────────────────────────────────────────────────
// 辅助
// ─────────────────────────────────────────────────────────────

// mustPackageService 用固定时钟构造服务，失败即终止测试。
func mustPackageService(t *testing.T, repo ResourcePackRepository) *PackageService {
	t.Helper()
	svc, err := NewPackageService(repo, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatalf("NewPackageService: %v", err)
	}
	return svc
}

// 编译期断言：httpx.Page 的泛型实例化与 NewPage 返回值一致（防签名漂移）。
var _ = httpx.NewPage[packageDTO]
