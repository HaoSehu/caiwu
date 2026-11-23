// AllTables 返回 `etl data` 的完整迁移清单（顺序即依赖顺序）。
//
// 单一真源：`cmd/etl/data.go` 与 `TestAllTablesCovered` 都从这里取，
// 避免「新增表只改一处」造成清单漂移。
package migrate

// 顺序即依赖顺序：被引用的表在前（roles → admin_users → …）。
func AllTables() []Table {
	var out []Table
	out = append(out, []Table{
		RolesTable{}, AdminUsersTable{}, AdminUserRolesTable{}, AdminLoginLogsTable{},
		UsersTable{}, APIKeysTable{},
		FinanceAccountsTable{}, FinanceLedgerTable{},
		BillingInvoicesTable{}, BillingInvoiceItemsTable{}, BillingOrdersTable{},
		BillingPaymentsTable{}, BillingRechargeRecordsTable{},
		ProductTypesTable{}, ProductsTable{}, ServicesTable{},
		ContentCategoriesTable{}, ContentArticlesTable{},
		TicketsTable{}, TicketRepliesTable{},
		ReferralRewardsTable{}, ReferralWithdrawalsTable{}, ReferralAccountLogsTable{},
		SmsAccountsTable{}, SmsSignaturesTable{}, SmsMessagesTable{}, SmsPricingRulesTable{},
		AccountTransactionsTable{}, FinanceConsumptionsTable{}, FinanceFundingLotsTable{},
		PaymentCallbacksTable{}, GatewayLogsTable{}, ActivityLogsTable{},
		CouponsTable{}, CouponCampaignsTable{}, UserCouponsTable{},
		UserAccountsTable{}, MemberLevelGroupDiscountsTable{},
		FinanceRefundsTable{}, FinanceRefundAllocationsTable{},
		FinanceOperationsTable{}, FinanceReconciliationDiffsTable{},
		ExperienceTemplatesTable{},
	}...)
	out = append(out, SMSUniformTables()...)
	out = append(out, PlatformUniformTables()...)
	return out
}
