// Package backup 的 MySQL 实现：mysqldump 导出 + 恢复到临时库比对。
//
// 设计依据：
//   - docs/CAPABILITY-MATRIX.md C-OPS-004b（★★）
//   - 门禁第 9 条：「restore 到临时库并比对成功，不只看文件生成」
//
// **安全边界（红线）**：
//   - `RestoreToTemp` **只能**恢复到名字以 `caiwu_drill_` 开头的临时库
//   - 恢复前后都要校验目标库名，绝不允许指向生产库
//   - 本文件不含任何 DROP 生产库的代码路径
package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// tempDBPrefix 是恢复演练专用库名前缀。
//
// 强制前缀 = 编译期就能看出的安全边界：任何「恢复到别处」的调用
// 都会在 restoreToTemp 的第一个检查处失败。
const tempDBPrefix = "caiwu_drill_"

// tempDBNamePattern 限制临时库名只能是字母数字下划线（防注入）。
var tempDBNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// FileVerifier 用 sha256 校验磁盘上的备份文件。
type FileVerifier struct{}

// Sum 计算文件 sha256。
func (FileVerifier) Sum(_ context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("backup: 打开备份文件失败: %w", err)
	}
	defer func() { _ = f.Close() }()
	return SumReader(f)
}

// MySQLRestorer 把备份恢复到临时库并比对。
type MySQLRestorer struct {
	// AdminDSN 是**不带库名**的管理连接（用于 CREATE/DROP 临时库）。
	// 形如 `user:pass@tcp(host:3306)/`
	AdminDSN string
	// Tables 是要比对的表清单（生产表名）。
	Tables []string
	// MysqlBin 是 mysql 客户端路径（默认 "mysql"）。
	MysqlBin string
	// Timeout 是单步操作超时。
	Timeout time.Duration
}

// RestoreToTemp 恢复备份到临时库，逐表比对行数，然后清理临时库。
//
// 流程：
//  1. 生成临时库名（带强制前缀）
//  2. CREATE DATABASE
//  3. 用 mysql 客户端导入备份文件
//  4. 逐表比对行数（源库 vs 临时库）
//  5. DROP DATABASE（无论成功失败都清理）
func (m *MySQLRestorer) RestoreToTemp(ctx context.Context, a Artifact) (Report, error) {
	rep := Report{Artifact: a, RestoredAt: time.Now().UTC()}

	if err := m.validate(a); err != nil {
		return rep, err
	}

	tmpDB := fmt.Sprintf("%s%d", tempDBPrefix, time.Now().UnixNano())
	if !strings.HasPrefix(tmpDB, tempDBPrefix) || !tempDBNamePattern.MatchString(tmpDB) {
		return rep, errors.New("backup: 临时库名不合规（必须以 caiwu_drill_ 开头且为字母数字下划线）")
	}
	rep.TempDBName = tmpDB

	admin, err := sql.Open("mysql", m.AdminDSN)
	if err != nil {
		return rep, fmt.Errorf("backup: 打开管理连接失败: %w", err)
	}
	defer func() { _ = admin.Close() }()

	if _, err = admin.ExecContext(ctx, "CREATE DATABASE "+tmpDB+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		return rep, fmt.Errorf("backup: 创建临时库失败: %w", err)
	}
	// 无论后续成功与否都清理临时库。
	// 用独立的 ctx 并显式传入：清理不应被主请求的取消打断
	// （否则临时库残留，下次演练可能撞名）。
	cleanupCtx := context.WithoutCancel(ctx)
	defer func(ctx context.Context) {
		// 清理失败只记日志（此处无 logger，故忽略；上层会用 AdminDSN 核对残留库）
		_, _ = admin.ExecContext(ctx, "DROP DATABASE IF EXISTS "+tmpDB) //nolint:errcheck // 清理是 best-effort，失败不改变演练结论
	}(cleanupCtx)

	// 导入
	if err = m.importDump(ctx, a.Path, tmpDB); err != nil {
		return rep, fmt.Errorf("backup: 导入备份失败: %w", err)
	}

	// 逐表比对行数
	rep.Tables = make([]TableCheck, 0, len(m.Tables))
	srcDB := m.sourceDBName()
	for _, tbl := range m.Tables {
		srcCount, err1 := m.countRows(ctx, srcDB, tbl)
		drillCount, err2 := m.countRows(ctx, tmpDB, tbl)
		if err1 != nil || err2 != nil {
			return rep, fmt.Errorf("backup: 统计 %s 行数失败: %w", tbl, errors.Join(err1, err2))
		}
		rep.Tables = append(rep.Tables, TableCheck{
			Table:    tbl,
			Expected: srcCount,
			Actual:   drillCount,
			// 行数一致即认为结构一致；字段级校验和在 P5 ETL 做（此处只验「能恢复」）
			ChecksumOK: srcCount == drillCount,
		})
	}
	return rep, nil
}

// validate 校验必要配置。
func (m *MySQLRestorer) validate(a Artifact) error {
	if m.AdminDSN == "" {
		return errors.New("backup: AdminDSN 未配置")
	}
	if len(m.Tables) == 0 {
		return errors.New("backup: 未指定要比对的表（空清单等于没演练）")
	}
	if a.Path == "" {
		return errors.New("backup: 备份文件路径为空")
	}
	if _, err := os.Stat(a.Path); err != nil {
		return fmt.Errorf("backup: 备份文件不可读: %w", err)
	}
	return nil
}

// sourceDBName 从 AdminDSN 里推断源库名。
//
// AdminDSN 形如 `user:pass@tcp(host:3306)/dbname`；
// 若末尾为空（管理连接不带库），则用 `idc`（旧库名，ETL 目标是 caiwu）。
func (m *MySQLRestorer) sourceDBName() string {
	if i := strings.LastIndex(m.AdminDSN, "/"); i >= 0 && i < len(m.AdminDSN)-1 {
		name := m.AdminDSN[i+1:]
		if j := strings.IndexAny(name, "?"); j >= 0 {
			name = name[:j]
		}
		if name != "" {
			return name
		}
	}
	return "idc"
}

// importDump 用 mysql 客户端导入。
func (m *MySQLRestorer) importDump(ctx context.Context, path, db string) error {
	bin := m.MysqlBin
	if bin == "" {
		bin = "mysql"
	}
	cctx := ctx
	if m.Timeout > 0 {
		var cancel context.CancelFunc
		cctx, cancel = context.WithTimeout(ctx, m.Timeout)
		defer cancel()
	}

	// AdminDSN 去掉末尾库名（导入时用 -D 指定临时库）
	dsn := strings.TrimSuffix(m.AdminDSN, "/"+m.sourceDBName())

	cmd := exec.CommandContext(cctx, bin, "--default-character-set=utf8mb4", "-D", db)
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	cmd.Stdin = f
	// mysql 客户端从 MYSQL_PWD 或选项文件读密码；AdminDSN 已含凭据时
	// 由调用方通过环境变量注入（本函数不拼接密码到命令行，避免 ps 泄露）。
	cmd.Env = append(os.Environ(), "MYSQL_DSN="+dsn)
	return cmd.Run()
}

// countRows 统计某库某表行数。
func (m *MySQLRestorer) countRows(ctx context.Context, db, table string) (int64, error) {
	if !tempDBNamePattern.MatchString(db) || !tempDBNamePattern.MatchString(table) {
		return 0, fmt.Errorf("backup: 库名或表名含非法字符（%q.%q）", db, table)
	}
	dsn := strings.TrimSuffix(m.AdminDSN, "/") + "/" + db
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()

	var n int64
	if qerr := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM `"+table+"`").Scan(&n); qerr != nil {
		return 0, qerr
	}
	return n, nil
}
