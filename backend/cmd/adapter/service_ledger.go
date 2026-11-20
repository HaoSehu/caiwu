package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/finance"
)

func (r *FinanceLedgerQueryRepo) ReadServiceLedger(ctx context.Context, userID, serviceID uint64, limit, offset int) (finance.ServiceLedgerResult, error) {
	var result finance.ServiceLedgerResult
	if r == nil || r.db == nil || r.q == nil {
		return result, errFinanceLedgerReposNotReady
	}
	if userID == 0 || serviceID == 0 {
		return result, errors.New("service ledger requires a user and service")
	}
	lim, off, err := ledgerPageArgs(limit, offset)
	if err != nil {
		return result, err
	}
	// One snapshot: a concurrent payment cannot land between the totals and list.
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)
	id := strconv.FormatUint(serviceID, 10)
	totals, err := q.ServiceLedgerTotals(ctx, dbgen.ServiceLedgerTotalsParams{UserID: userID, ServiceIDText: id})
	if err != nil {
		return result, err
	}
	if result.Summary.IncomeCents, err = aggregateCents(totals.Income); err != nil {
		return result, err
	}
	if result.Summary.ExpenseCents, err = aggregateCents(totals.Expense); err != nil {
		return result, err
	}
	if result.Summary.RefundCents, err = aggregateCents(totals.Refund); err != nil {
		return result, err
	}
	result.Total = totals.Total
	if int64(offset) < result.Total {
		rows, err := q.ListServiceLedger(ctx, dbgen.ListServiceLedgerParams{UserID: userID, ServiceIDText: id, Limit: lim, Offset: off})
		if err != nil {
			return result, err
		}
		result.Entries = make([]finance.ServiceLedgerEntry, 0, len(rows))
		for _, row := range rows {
			entry := finance.ServiceLedgerEntry{ID: row.ID, EntryNo: row.EntryNo, InvoiceNo: row.InvoiceNo, EventType: finance.EventType(row.EventType), ChangeCents: row.ChangeCents, CreatedAt: row.CreatedAt.UTC()}
			if row.Remark != "" {
				entry.Remark = &row.Remark
			}
			result.Entries = append(result.Entries, entry)
		}
	}
	return result, tx.Commit()
}

func aggregateCents(value any) (int64, error) {
	// CAST AS CHAR yields text/bytes, never round a SQL DECIMAL through float64.
	var text string
	switch n := value.(type) {
	case string:
		text = n
	case []byte:
		text = string(n)
	default:
		return 0, fmt.Errorf("unexpected service ledger aggregate type %T", value)
	}
	cents, err := strconv.ParseUint(text, 10, 63)
	if err != nil {
		return 0, fmt.Errorf("invalid service ledger aggregate: %w", err)
	}
	return int64(cents), nil
}
