package adapter

// BillingProvisioner 是 `billing.Provisioner` 的跨域实现：把「账单已付」
// 落成 catalog 服务实例，并写一条 provisioning 证据。
//
// # 边界
//
// 本适配器在 `cmd/adapter/`，是唯一允许同时看到 billing / catalog /
// provisioning 三组表的地方。billing 域只声明接口，不 import 另两域。
//
// # 幂等
//
// 以 `billing_invoices.service_id` 为幂等键：同一 invoiceID 重复调用返回
// 首次创建的服务实例，不再插入第二行。整个「读账单（FOR UPDATE）→ 插入
// 服务 → 回写 service_id → 写证据」在同一事务内完成。
//
// # 上游执行
//
// 本适配器只创建本地实例（status=0 开通中）并写 `recorded` 证据；真正的
// 上游调用由 provisioning 执行器（W1-3）按租约执行，成功后推进 status/expires_at。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"caiwu/reconstruction/internal/billing"
)

// BillingProvisioner 把已付账单落成服务实例。
type BillingProvisioner struct {
	db *sql.DB
	tx billing.TxRunner
}

var _ billing.Provisioner = (*BillingProvisioner)(nil)

// NewBillingProvisioner 构造；db 与事务执行器都不得为 nil。
func NewBillingProvisioner(db *sql.DB, tx billing.TxRunner) (*BillingProvisioner, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	if tx == nil {
		return nil, errors.New("adapter: billing.TxRunner 不能为 nil（开通必须与回写同事务）")
	}
	return &BillingProvisioner{db: db, tx: tx}, nil
}

// Provision 为账单创建（或幂等取回）服务实例。
func (p *BillingProvisioner) Provision(ctx context.Context, invoiceID, userID, productID uint64) (uint64, error) {
	if invoiceID == 0 || userID == 0 || productID == 0 {
		return 0, fmt.Errorf("adapter: 开通入参非法（invoice=%d user=%d product=%d）", invoiceID, userID, productID)
	}

	var serviceID uint64
	err := p.tx.RunInTx(ctx, func(txCtx context.Context) error {
		conn := billingConn(txCtx, p.db)

		var (
			existing  sql.NullInt64
			cycle     sql.NullString
			amount    sql.NullInt64
			payable   sql.NullInt64
			configRaw sql.NullString
		)
		err := conn.QueryRowContext(txCtx, `
SELECT service_id, billing_cycle, amount_cents, payable_cents, config_snapshot
FROM billing_invoices
WHERE id = ?
FOR UPDATE`, invoiceID).Scan(&existing, &cycle, &amount, &payable, &configRaw)
		if errors.Is(err, sql.ErrNoRows) {
			return billing.ErrInvoiceNotFound
		}
		if err != nil {
			return fmt.Errorf("adapter: 行锁读取账单 %d 失败: %w", invoiceID, err)
		}
		// 幂等：已开通直接返回，不再插入。
		if existing.Valid && existing.Int64 > 0 {
			serviceID = uint64(existing.Int64)
			return nil
		}

		var productName, productType string
		err = conn.QueryRowContext(txCtx, `
SELECT name, product_type
FROM catalog_products
WHERE id = ? AND deleted_at IS NULL`, productID).Scan(&productName, &productType)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("adapter: 商品 %d 不存在或已删除，无法开通", productID)
		}
		if err != nil {
			return fmt.Errorf("adapter: 读取商品 %d 失败: %w", productID, err)
		}

		cycleValue := "monthly"
		if cycle.Valid && strings.TrimSpace(cycle.String) != "" {
			cycleValue = cycle.String
		}
		amountCents := payable.Int64
		if !payable.Valid || amountCents <= 0 {
			amountCents = amount.Int64
		}
		if amountCents < 0 {
			amountCents = 0
		}

		var configSnapshot any
		if configRaw.Valid && strings.TrimSpace(configRaw.String) != "" {
			configSnapshot = json.RawMessage(configRaw.String)
		}
		provisionData, merr := json.Marshal(map[string]any{
			"source":          "billing.activate",
			"product_type":    productType,
			"config_snapshot": configSnapshot,
		})
		if merr != nil {
			return fmt.Errorf("adapter: 构造开通数据失败: %w", merr)
		}

		res, ierr := conn.ExecContext(txCtx, `
INSERT INTO catalog_services (
  user_id, product_id, invoice_id, name, domain, billing_cycle,
  amount_cents, status, provision_data, provision_attempts, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, 1, UTC_TIMESTAMP(3), UTC_TIMESTAMP(3))`,
			userID, productID, invoiceID, productName, hostnameFromConfig(configRaw.String),
			cycleValue, amountCents, provisionData)
		if ierr != nil {
			return fmt.Errorf("adapter: 创建服务实例失败: %w", ierr)
		}
		newID, ierr := res.LastInsertId()
		if ierr != nil {
			return fmt.Errorf("adapter: 读取新服务实例 ID 失败: %w", ierr)
		}
		serviceID = uint64(newID)

		if _, uerr := conn.ExecContext(txCtx, `
UPDATE billing_invoices
SET service_id = ?, updated_at = UTC_TIMESTAMP(3)
WHERE id = ?`, serviceID, invoiceID); uerr != nil {
			return fmt.Errorf("adapter: 回写账单 %d 的 service_id 失败: %w", invoiceID, uerr)
		}

		meta, merr := json.Marshal(map[string]any{
			"invoice_id": invoiceID,
			"product_id": productID,
			"user_id":    userID,
		})
		if merr != nil {
			return fmt.Errorf("adapter: 构造开通证据失败: %w", merr)
		}
		if _, aerr := conn.ExecContext(txCtx, `
INSERT INTO provisioning_service_provision_attempts (
  service_id, action, attempt_status, request_meta_json, attempted_at, created_at, updated_at
) VALUES (?, 'provision', 'recorded', ?, UTC_TIMESTAMP(3), UTC_TIMESTAMP(3), UTC_TIMESTAMP(3))`,
			serviceID, meta); aerr != nil {
			return fmt.Errorf("adapter: 写开通证据失败: %w", aerr)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return serviceID, nil
}

// hostnameFromConfig 从下单配置快照里取主机名（兼容 hostname/domain 两种键）。
func hostnameFromConfig(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return ""
	}
	for _, key := range []string{"hostname", "domain", "server_name"} {
		if v, ok := payload[key].(string); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}
