package adapter

// 营销 SQL 声明文件（`db/queries/notification/marketing.sql`）与适配器常量的一致性断言。
//
// # 为什么需要这条用例
//
// 本批硬约束禁止改 `db/gen/**`，因此适配器 `notification_marketing.go` 用
// **手写参数化 SQL**（与 .sql 文件逐字等价）。两条路径一旦分叉，协调者跑完
// `sqlc generate` 后拿到的是另一条语义——而生成物会替换手写常量，分叉的表现
// 是「上线后回执不幂等」「归属条件消失」这类在单测（用 mock 断言手写 SQL）里
// 看不出来的事故。
//
// 本用例直接读声明文件做文本断言，**不依赖 sqlc 生成物**，因此在重新生成之前
// 就能把分叉钉死（同 `TestSQLBillingRechargeDeclFileMatchesAdapter` 的口径）。
//
// # 断言什么、为什么只断言关键片段
//
// 逐字比较整条 SQL 会因空白/缩进差异天天误报（两份文件由不同人格式化成不同样子）。
// 这里只钉「语义承载片段」：一旦它消失，语义就变了，而不只是排版变了。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMarketingSQLDeclFileMatchesAdapter 声明文件必须含适配器依赖的全部语义片段。
func TestMarketingSQLDeclFileMatchesAdapter(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "db", "queries", "notification", "marketing.sql"))
	if err != nil {
		t.Fatalf("读取声明文件失败: %v", err)
	}
	decl := string(raw)
	// 适配器与声明文件都忽略空白后的比较：把声明文件归一，再断言片段存在。
	compact := strings.Join(strings.Fields(decl), "")

	// ── 1. 回执的两条 UPDATE 必须都带归属条件（越权写的唯一防线）──
	//
	// 只有一条带、或两条都不带，都会让任意一把开放 API 密钥改他人投递状态。
	// 计数锚在 `UPDATE ... JOIN` 上而不是 `JOIN ...`：读取归属的 SELECT 也含
	// 同一个 JOIN，把它算进来会让「漏了一条 UPDATE 的归属条件」被误判为通过。
	updateJoin := "UPDATEnotification_message_deliveriesdJOINnotification_message_recipientsrONr.id=d.recipient_id"
	if got := strings.Count(compact, updateJoin); got != 2 {
		t.Fatalf("声明文件里 `UPDATE ... JOIN notification_message_recipients` 出现 %d 次，期望 2（delivered + failed）", got)
	}
	// 归属条件出现次数 ≥ 3：两条 UPDATE 各一次 + 读取归属的 SELECT 一次。
	// 少于 3 说明某条写语句丢了归属条件（**或** Select 被删，后者会让分类逻辑
	// 退化成「什么都算 Ignored」）。不写「恰好 3」：将来增加回执状态时
	// 语句数会变，但「每条写语句都带归属」这条不变量不变。
	if got := strings.Count(compact, "r.audience='customer'ANDr.account_id=?"); got < 3 {
		t.Fatalf("归属条件 `r.audience='customer' AND r.account_id = ?` 出现 %d 次，期望 ≥ 3（两条 UPDATE + 一次归属读取）", got)
	}

	// ── 2. 两条 CAS 白名单必须在声明文件里（幂等 + 不倒退）──
	if !strings.Contains(compact, "ANDd.status<>'delivered'") {
		t.Fatal("delivered 的 CAS 条件 `d.status <> 'delivered'` 缺失：重复上报会重复写")
	}
	if !strings.Contains(compact, "ANDd.statusIN('pending','processing','accepted')") {
		t.Fatal("failed 的 CAS 白名单缺失：迟到的失败回执会推翻已送达任务")
	}

	// ── 3. 场景列表的 UNION 归并（库里没有场景表，INNER JOIN 会丢行）──
	if !strings.Contains(compact, "SELECTaudienceASaudience,message_typeASscene_code") {
		t.Fatal("场景列表缺少配置行分支（UNION ALL）")
	}
	if !strings.Contains(compact, "SELECTaudience,scene_code,updated_at,0,channel") {
		t.Fatal("场景列表缺少模板关联行分支")
	}
	// 只配了模板、尚未建配置的场景必须仍能出现 → 必须是 UNION ALL（不是 JOIN）。
	if !strings.Contains(compact, "UNIONALL") {
		t.Fatal("场景列表必须用 UNION ALL 保留两侧独有的场景")
	}

	// ── 4. 活动面额必须从券模板复制（活动表列是 NOT NULL 且带 CHECK）──
	if !strings.Contains(compact, "cp.discount_scope,cp.discount_type,cp.discount_value_cents,cp.discount_percent_bp") {
		t.Fatal("活动创建缺少从券模板复制面额的列")
	}
	if !strings.Contains(compact, "FROMbilling_couponscpWHEREcp.id=?ANDcp.deleted_atISNULL") {
		t.Fatal("活动创建缺少「券模板存在且未软删」条件（会复制到已删除模板）")
	}

	// ── 5. 软删的券不计入活动统计 ──
	if got := strings.Count(compact, "cp.deleted_atISNULL"); got < 2 {
		t.Fatalf("活动派生列只有 %d 处过滤 deleted_at，期望 ≥ 2（coupon_id 反推 + 张数统计）", got)
	}

	// ── 6. 大使列表的 MIN 子查询（同一档位被多会员共享时不重复行）──
	if !strings.Contains(compact, "SELECTMIN(u2.id)FROMidentity_usersu2") {
		t.Fatal("大使列表缺少 MIN 子查询：多会员共享档位会让列表出现重复行（total 与实际不符）")
	}
	// 只读脱敏列，不得出现明文 phone。
	if strings.Contains(compact, "u.phone,") || strings.Contains(compact, "SELECTphone") {
		t.Fatal("大使列表查询了明文 phone：契约只要 phone_masked")
	}
}

// TestMarketingSQLDeclFileMentionsEncryptedCipher 确认声明文件明确标注密文边界。
//
// 密文只透传是本域红线（P0 R-23）：声明文件是后续维护者最先读的地方，
// 少了这条说明，下一个人很可能在此处「顺手解密一下」。
func TestMarketingSQLDeclFileMentionsEncryptedCipher(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "db", "queries", "notification", "marketing.sql"))
	if err != nil {
		t.Fatalf("读取声明文件失败: %v", err)
	}
	decl := string(raw)
	for _, want := range []string{
		"configuration_encrypted",
		"密文",
		"provider_reported_failure",
	} {
		if !strings.Contains(decl, want) {
			t.Fatalf("声明文件缺少关键说明 %q（密文边界与回执安全码必须写在 SQL 旁边）", want)
		}
	}
}
