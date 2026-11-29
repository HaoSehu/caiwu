package main

// 退款接线的 fail-closed 语义测试。
//
// 退款链路已接通（仓储 + 事务执行器 + 结算编排），但两侧的权益回收都是
// 报错桩。这些测试把「桩必须返回业务错误、而不是 nil / 普通 error」钉死：
//   - 返回 nil → 权益未回收却继续退款，套利窗口
//   - 返回普通 error → 经 errs.From 归一成 500，把「未接线」伪装成服务端 bug
//
// 同时验证装配本身能走通（billing 不再被兜成整域 503）。
// 桩换成真实实现时，这些测试应当删除，而不是放宽断言。

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	// 注册 mysql 驱动：sql.Open 只按名字解析，不拨号（见 TestBuildHandlersWithLazyDB）。
	_ "github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/cmd/adapter"
	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/errs"
)

func TestUnwiredEntitlementRevokersFailClosed(t *testing.T) {
	revokers := map[string]interface {
		RevokeForInvoice(ctx context.Context, invoiceID uint64, reason string) error
	}{
		"financeUnwiredRevoker": financeUnwiredRevoker{},
		"billingUnwiredRevoker": billingUnwiredRevoker{},
	}

	for name, r := range revokers {
		t.Run(name, func(t *testing.T) {
			err := r.RevokeForInvoice(context.Background(), 42, "测试")
			if err == nil {
				t.Fatal("权益回收桩返回了 nil：退款会在权益未回收的情况下继续，形成套利窗口")
			}

			biz := errs.As(err)
			if biz == nil {
				t.Fatalf("桩返回的不是业务错误（会被归一成 500）：%v", err)
			}
			if biz.Code != errs.CodeBILRefundRequiresEntitlement {
				t.Fatalf("错误码 = %q，期望 %q", biz.Code, errs.CodeBILRefundRequiresEntitlement)
			}
			// 用 Status 反推 HTTP 状态，保证对外真的是 409 而不是 500。
			if got := errs.Status(biz.Code); got != http.StatusConflict {
				t.Fatalf("HTTP 状态 = %d，期望 409（未接线是业务拒绝，不是服务端故障）", got)
			}
			// 原始原因必须挂在错误链上，供日志定位「未接线」。
			if biz.Cause() == nil || biz.Cause().Error() != errEntitlementRevokeUnwired {
				t.Fatalf("原始原因 = %v，期望 %q", biz.Cause(), errEntitlementRevokeUnwired)
			}
		})
	}
}

// TestRefundServiceRejectsWhenRevokerUnwired 验证「回收失败 → 整笔拒绝」。
//
// 用 billingUnwiredRevoker 驱动真实的 `billing.RefundService.Create`：
// 仓储是内存替身，**记录 InsertRefund 是否被调用**。断言两件事：
//   - 返回 409 `BIL_REFUND_REQUIRES_ENTITLEMENT`（不是 500、不是 503）
//   - 退款单没有被写：权益未回收就落退款单会形成套利。
//
// 不经过 HTTP：handler 在退款前会先读账单（需要 DB），而这里要钉的是
// 「回收器在第一笔写之前就拒绝」这一服务层事实。
func TestRefundServiceRejectsWhenRevokerUnwired(t *testing.T) {
	repo := &recordingRefundRepo{}
	auditor, err := adapter.NewSlogAuditor(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewSlogAuditor: %v", err)
	}
	svc, err := billing.NewRefundService(repo, billingUnwiredRevoker{},
		auditor, adapter.NewMemoryBillingLock())
	if err != nil {
		t.Fatalf("NewRefundService: %v", err)
	}

	_, err = svc.Create(context.Background(), &billing.RefundRequest{
		InvoiceID:       1,
		AmountCents:     100,
		RefundableCents: 100,
		IdempotencyKey:  "test-key-0123456789",
		Reason:          "测试",
	})
	if err == nil {
		t.Fatal("权益回收未接线却退款成功")
	}
	biz := errs.As(err)
	if biz == nil {
		t.Fatalf("不是业务错误（会被归一成 500）：%v", err)
	}
	if biz.Code != errs.CodeBILRefundRequiresEntitlement {
		t.Fatalf("错误码 = %q，期望 %q", biz.Code, errs.CodeBILRefundRequiresEntitlement)
	}
	if repo.inserted {
		t.Fatal("回收失败却写了退款单：钱会退出去而权益仍在")
	}
}

// recordingRefundRepo 是 billing.RefundRepository 的内存替身。
//
// 只记录「是否被写入」：本测试只关心 revoker 是否在写之前就拒绝。
type recordingRefundRepo struct {
	inserted bool
}

func (r *recordingRefundRepo) SumRefundedForInvoice(context.Context, uint64) (int64, error) {
	return 0, nil
}

func (r *recordingRefundRepo) InsertRefund(context.Context, *billing.RefundRecord) (uint64, error) {
	r.inserted = true
	return 1, nil
}

// TestBuildHandlersWithLazyDB 验证退款链路的装配能走通。
//
// 惰性连接池不拨号，构造（而非使用）全部适配器足够。它同时钉住
// 「billing 不再被 registerLeftovers 兜成 503」：覆盖路由数必须等于表中
// 条数，否则说明有域漏挂 Mount*。
func TestBuildHandlersWithLazyDB(t *testing.T) {
	db, err := sql.Open("mysql", "user:pass@tcp(127.0.0.1:1)/caiwu_test")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	cfg := &config.Config{Env: "local", JWT: testJWTConfig()}
	authMgr, authRev, err := newAuthManager(cfg, nil)
	if err != nil {
		t.Fatalf("newAuthManager: %v", err)
	}

	// 必须给一个**合法**的 APP_KEY：API 密钥写路径（创建/更新/删除/调用记录）
	// 依赖加密器，缺 APP_KEY 时那四条路由**按设计不挂载**（见 apikey.go 文件头）。
	// 用空配置会让本用例把「有意的降级」误判成「装配缺口」。
	h, err := buildHandlers(db, authMgr, testJWTConfig(), authRev, config.CryptoConfig{
		AppKey: "base64:Y2Fpd3UtdGVzdC1rZXktY2Fpd3UtdGVzdC1rZXktYWI=",
	}, nil, "https://console.example.com", config.MediaConfig{
		// 用临时目录而不是空配置：空 Root 会让媒体存储初始化失败，
		// 上传端点不挂载，本用例会把「配置缺失」误判成「装配缺口」。
		Root: t.TempDir(),
	}, config.PaymentConfig{})
	if err != nil {
		t.Fatalf("buildHandlers: %v", err)
	}
	covered := probeCovered(h)
	for _, rt := range apiRoutes {
		// open 路由由 `mountOpenRoutes` 单独注册（不经过任何域 Handler），
		// `probeCovered` 只探测各域 `Mount*`，因此覆盖不到它们。
		// 它们是否注册由 `verifyRouteTable` 在装配期强制校验。
		if rt.auth == authOpen {
			continue
		}
		// MFA 依赖 Redis：本测试传 nil，`h.mfa` 为 nil，`probeCovered` 自然跳过。
		// 生产装配必传 Redis（`prod` 环境本就强制要求），因此这里只验证
		// 「有 Redis 时会挂载」由 MFA 自己的测试覆盖。
		// MFA/代登录依赖 Redis；充值渠道依赖 RechargeChannelReader；
		// 两者都在能力缺失时**不挂载**（而不是启动失败）。
		if strings.HasPrefix(rt.path, "/admin/auth/mfa/") ||
			rt.path == "/admin/auth/login/mfa" ||
			rt.path == "/admin/auth/login_as/exchange" ||
			rt.path == "/admin/identity/users/{id}/login_as" ||
			strings.HasPrefix(rt.path, "/client/recharges/") {
			continue
		}
		// 工单附件上传依赖对象存储（uploader 为 nil 时不注册）；
		// 角色端点依赖 `RoleStore`（测试 fixture 未注入）。
		// 两者都是「能力缺失时不挂载」的有意设计，不是装配遗漏。
		if rt.path == "/client/tickets/attachments" || strings.HasPrefix(rt.path, "/admin/roles") {
			continue
		}
		// VNC 兑换依赖 Redis（一次性语义）+ relay 地址；本测试两者都没有，
		// handler 按设计不挂载。生产装配两者齐备时由 `probeCovered` 覆盖。
		if rt.path == "/client/vnc_tickets/{ticket}" {
			continue
		}
		// 媒体文件读取依赖 MEDIA_ROOT；测试 fixture 用的临时目录若为空，
		// NewStaticHandler 返回 nil 按设计不挂载（未配置媒体目录的部署本来
		// 就没有文件可读）。生产装配有 root 时由 probeCovered 覆盖。
		if rt.path == "/media/*" {
			continue
		}
		if !covered[rt.key()] {
			t.Errorf("路由 %s 未注册（billing 接线后不应再依赖 registerLeftovers 兜底）", rt.key())
		}
	}
}
