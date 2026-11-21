package referral

// 领域映射的单测。
//
// # 为什么这些映射必须逐条测
//
// 本域有三套「序号/词表不一致」的映射，任何一处按序号对齐都会静默错位，
// 且错位后**接口仍然 200、字段类型仍然合法**——只有对着业务语义读才发现：
//
//	提现 DB 2 = 已拒绝，契约序号 2 = paid
//	提现 DB 3 = 已打款，契约序号 3 = rejected
//	流水 DB reward_reversed 在契约里没有同名枚举
//
// 所以这里对每个 DB 值逐一断言契约值，而不是只测「代表性样本」。

import (
	"errors"
	"testing"
)

// TestWithdrawalStatusMapping_ByName 逐值断言提现状态映射。
//
// 这是本域最高风险的一张表：按序号直传会把「拒绝」渲染成「已打款」。
func TestWithdrawalStatusMapping_ByName(t *testing.T) {
	cases := []struct {
		db   int8
		want string
	}{
		{withdrawalStatusPendingDB, WithdrawalStatusPending},
		{withdrawalStatusApprovedDB, WithdrawalStatusApproved},
		{withdrawalStatusRejectedDB, WithdrawalStatusRejected},
		{withdrawalStatusPaidDB, WithdrawalStatusPaid},
		{withdrawalStatusFailedDB, WithdrawalStatusFailed},
	}
	for _, c := range cases {
		if got := WithdrawalStatusFromDB(c.db); got != c.want {
			t.Errorf("WithdrawalStatusFromDB(%d) = %q，期望 %q（按名字映射，不是按序号）",
				c.db, got, c.want)
		}
	}
}

// TestWithdrawalStatusMapping_SequenceWouldBeWrong 显式证明「按序号取」是错的。
//
// 这条用例的价值是把「为什么必须按名字」钉在测试里：若有人把实现改成
// `contractStatuses[db]`，本用例立即变红。
func TestWithdrawalStatusMapping_SequenceWouldBeWrong(t *testing.T) {
	// 契约枚举的「序号顺序」：pending, approved, paid, rejected, failed
	contractSequence := []string{
		WithdrawalStatusPending, WithdrawalStatusApproved,
		WithdrawalStatusPaid, WithdrawalStatusRejected, WithdrawalStatusFailed,
	}
	for db, want := range map[int8]string{
		withdrawalStatusPendingDB:  WithdrawalStatusPending,
		withdrawalStatusApprovedDB: WithdrawalStatusApproved,
		withdrawalStatusRejectedDB: WithdrawalStatusRejected, // 序号 2，但契约序号 2 是 paid
		withdrawalStatusPaidDB:     WithdrawalStatusPaid,     // 序号 3，但契约序号 3 是 rejected
		withdrawalStatusFailedDB:   WithdrawalStatusFailed,
	} {
		got := WithdrawalStatusFromDB(db)
		if got != want {
			t.Fatalf("DB %d 映射 = %q，期望 %q", db, got, want)
		}
		if contractSequence[db] != want {
			// 预期内的不相等：这条只是记录「两套序号确实不同」，
			// 若哪天相等了说明枚举被重排，本用例提醒复核映射表。
			t.Logf("DB %d：按序号会得到 %q，正确值是 %q（两套序号不同，符合预期）",
				db, contractSequence[db], want)
		}
	}
}

// TestRewardStatusMapping 逐值断言奖励状态映射。
func TestRewardStatusMapping(t *testing.T) {
	cases := []struct {
		db   int8
		want string
	}{
		{rewardStatusFrozenDB, RewardStatusFrozen},
		{rewardStatusReleasedDB, RewardStatusReleased},
		{rewardStatusCancelledDB, RewardStatusCancelled},
	}
	for _, c := range cases {
		if got := RewardStatusFromDB(c.db); got != c.want {
			t.Errorf("RewardStatusFromDB(%d) = %q，期望 %q", c.db, got, c.want)
		}
	}
}

// TestUnknownStatusPassThrough 未知状态必须原样透出，不得编造。
//
// 编造一个「看起来合理」的状态（如把 9 说成 frozen）会让运营把数据异常
// 当成正常状态，是本域最危险的降级方向。
func TestUnknownStatusPassThrough(t *testing.T) {
	if got := RewardStatusFromDB(9); got != "9" {
		t.Errorf("未知奖励状态应原样输出 \"9\"，实际 %q", got)
	}
	if got := WithdrawalStatusFromDB(9); got != "9" {
		t.Errorf("未知提现状态应原样输出 \"9\"，实际 %q", got)
	}
	if got := LedgerTypeFromDB("some_new_event"); got != "some_new_event" {
		t.Errorf("未知事件词应原样输出，实际 %q", got)
	}
}

// TestLedgerTypeMapping 逐值断言流水事件映射，并验证两个「孤儿」的处理。
func TestLedgerTypeMapping(t *testing.T) {
	cases := []struct {
		db   string
		want string
	}{
		{eventRewardFrozenDB, LedgerTypeRewardFrozen},
		{eventRewardReleasedDB, LedgerTypeRewardReleased},
		{eventRewardReversedDB, LedgerTypeAdjustment}, // 契约无 reward_reversed，落 adjustment
		{eventWithdrawApplyDB, LedgerTypeWithdrawalRequest},
		{eventWithdrawApproveDB, LedgerTypeWithdrawalPaid},
		{eventWithdrawRejectDB, LedgerTypeWithdrawalReject},
	}
	for _, c := range cases {
		if got := LedgerTypeFromDB(c.db); got != c.want {
			t.Errorf("LedgerTypeFromDB(%q) = %q，期望 %q", c.db, got, c.want)
		}
	}
}

// TestLedgerFilterEvents 筛选用映射。
func TestLedgerFilterEvents(t *testing.T) {
	// 空串 = 无筛选
	if evs, ok := LedgerFilterEvents(""); !ok || evs != nil {
		t.Errorf("空筛选应返回 (nil,true)，实际 (%v,%v)", evs, ok)
	}
	// 已知值 → 单元素集合
	evs, ok := LedgerFilterEvents(LedgerTypeAdjustment)
	if !ok || len(evs) != 1 || evs[0] != eventRewardReversedDB {
		t.Errorf("adjustment 应映射到 reward_reversed，实际 (%v,%v)", evs, ok)
	}
	// 未知值 → ok=false（handler 转 422）
	if _, ok := LedgerFilterEvents("bogus"); ok {
		t.Error("未知筛选值应返回 ok=false，不能静默变成「不过滤」")
	}
}

// TestStatusFilters 筛选解析。
func TestStatusFilters(t *testing.T) {
	if db, ok := ParseRewardStatusFilter(RewardStatusCancelled); !ok || db != rewardStatusCancelledDB {
		t.Errorf("ParseRewardStatusFilter(cancelled) = (%d,%v)", db, ok)
	}
	if _, ok := ParseRewardStatusFilter("bogus"); ok {
		t.Error("未知奖励筛选值应 ok=false")
	}
	if db, ok := ParseWithdrawalStatusFilter(WithdrawalStatusPaid); !ok || db != withdrawalStatusPaidDB {
		t.Errorf("ParseWithdrawalStatusFilter(paid) = (%d,%v)", db, ok)
	}
	if _, ok := ParseWithdrawalStatusFilter("bogus"); ok {
		t.Error("未知提现筛选值应 ok=false")
	}
}

// TestLedgerBalanceAfter 按事件类型挑四列快照。
//
// 四列取不同的值，使「取错列」立刻可见。
func TestLedgerBalanceAfter(t *testing.T) {
	const frozen, available, pending, withdrawn = int64(11), int64(22), int64(33), int64(44)
	cases := []struct {
		typ  string
		want int64
	}{
		{LedgerTypeRewardFrozen, frozen},
		{LedgerTypeRewardReleased, available},
		{LedgerTypeAdjustment, available},
		{LedgerTypeWithdrawalRequest, pending},
		{LedgerTypeWithdrawalPaid, withdrawn},
		{LedgerTypeWithdrawalReject, available},
		{"unknown", available}, // 与旧系统 default 一致
	}
	for _, c := range cases {
		if got := LedgerBalanceAfter(c.typ, frozen, available, pending, withdrawn); got != c.want {
			t.Errorf("LedgerBalanceAfter(%q) = %d，期望 %d", c.typ, got, c.want)
		}
	}
}

// TestErrorsAreSentinels 确保哨兵错误可用 errors.Is 判定（handler 依赖它）。
func TestErrorsAreSentinels(t *testing.T) {
	wrapped := errors.New("wrap")
	if errors.Is(ErrWithdrawalNotFound, wrapped) {
		t.Fatal("哨兵不应等于任意错误")
	}
	if !errors.Is(ErrWithdrawalNotFound, ErrWithdrawalNotFound) {
		t.Fatal("errors.Is 应识别同一哨兵")
	}
}
