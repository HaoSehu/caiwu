package main

// 本文件实现 etl migrate 子命令：以**库方式**调用 golang-migrate。
//
// 为什么不用外部 migrate CLI：
//
//  deploy.sh 与 runbook 直接调 /app/bin/etl migrate，服务器只分发 5 个
//  静态二进制、不保证装了 migrate 命令；而 go install .../cmd/migrate
//  还需要 -tags mysql 才有 MySQL 驱动（OPS-MAKE-MIGRATE 已证实这条容易踩空）。
//  改为库调用后，迁移能力随 etl 分发，不再有第二个可执行文件与 tag 依赖。
//
// 行为边界：
//   1. status：只读，打印当前版本；
//   2. up --dry-run：只打印当前版本与将执行的文件数，不写库；
//   3. up：真正执行；dirty 版本拒绝继续（必须先人工 force，绝不自动 force）；
//   4. down：只有显式传 --yes 才执行，且财务域迁移禁止 down（红线）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	migratemysql "github.com/golang-migrate/migrate/v4/database/mysql"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	"caiwu/reconstruction/internal/platform/config"
)

// migrate 子命令的退出码（与 ops 脚本风格一致，便于告警区分原因）。
const (
	exitOK          = 0
	exitUsage       = 2
	exitConfig      = 3
	exitConnect     = 4
	exitMigrateFail = 5
	exitDirty       = 6
	exitForbidden   = 7
)

// financeMigrationMarkers 是「财务域迁移」的文件名标记。
//
// down 是红线：财务表禁止回滚（《重构任务文档》第三节）。这里按文件名
// 判定而不是解析 SQL——迁移内容可能是 DDL+DML 混合，解析易漏；文件名
// 是本项目唯一稳定的域标识（000001/000002 为 finance，000010 起为
// billing 等其它域，命名见 db/migrations）。
var financeMigrationMarkers = []string{"finance"}

// migrateUsage 是 migrate 子命令的帮助文本。
//
// 运维在服务器上排查时只有这一个二进制可查，帮助必须写清「哪个 flag 属于哪个动作」
// 以及要求的 DB_* 环境变量——否则容易把 --dry-run 用在 down 上而以为成功了。
const migrateUsage = `用法: etl migrate <status|up|down|force> [flags]

  status                         打印当前迁移版本（只读）
  up [--dry-run]                 执行全部待应用迁移；dry-run 只打印不写库
  down --yes [--steps N]         回滚 N 步（默认 1）；财务域迁移禁止回滚
  force --version N --yes        清除 dirty 标记并指定新版本（**仅人工核对后使用**）

常用 flags:
  --dir <path>     迁移文件目录（默认 <可执行文件目录>/db/migrations）
  --dry-run        仅与 up 连用
  --yes            down / force 必须显式确认
  --steps N        down 的步数
  --version N      force 的目标版本（-1 表示「无版本」）

环境变量（必填）: DB_HOST DB_PORT DB_USER DB_PASSWORD DB_NAME
`

// runMigrate 执行 migrate 子命令。args 为 migrate 之后的参数。
func runMigrate(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "用法: etl migrate <status|up|down> [flags]")
		return exitUsage
	}
	action := args[0]
	rest := args[1:]

	dryRun := hasFlag(rest, "--dry-run")
	confirm := hasFlag(rest, "--yes")
	dir := flagValue(rest, "--dir", defaultMigrationsDir())

	switch action {
	case "status", "up", "down", "force":
	case "-h", "--help", "help":
		fmt.Fprint(os.Stderr, migrateUsage)
		return exitOK
	default:
		fmt.Fprintf(os.Stderr, "未知 migrate 动作 %q（支持 status/up/down/force）\n", action)
		return exitUsage
	}

	cfg, err := config.LoadFor(config.RoleETL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置无效: %v\n", err)
		return exitConfig
	}

	mg, err := openMigrator(context.Background(), &cfg.DB, dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "迁移器初始化失败: %v\n", err)
		return exitConnect
	}
	defer func() {
		if cerr := mg.Close(); cerr != nil {
			fmt.Fprintf(os.Stderr, "关闭迁移器失败: %v\n", cerr)
		}
	}()

	cur, dirty, err := currentVersion(mg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取版本失败: %v\n", err)
		return exitConnect
	}
	fmt.Printf("当前版本: %s dirty=%v\n", versionText(cur), dirty)

	if dirty {
		// 脏版本上继续 up/down 都可能把 schema 带进更不可预测的状态。
		// 绝不自动 force：force 会把「迁移中途失败」伪装成成功。
		//
		// **但 force 与 status 必须放行**：
		//   - force 正是用来解 dirty 的，拦它等于把唯一出口堵死
		//     （第一次真库执行时 `migrate force` 就是被这里拦住的）；
		//   - status 是只读的，运维需要它看清「dirty 在哪个版本」才能决定
		//     force 到哪。
		if action != "force" && action != "status" {
			fmt.Fprintln(os.Stderr,
				"数据库处于 dirty 状态，拒绝继续。请人工核对后执行 "+
					"`etl migrate force --version N --yes`。")
			return exitDirty
		}
		if action == "status" {
			fmt.Fprintf(os.Stderr,
				"警告：数据库处于 dirty 状态（版本 %s）。核对 schema 后执行 "+
					"`etl migrate force --version N --yes` 修复。\n", versionText(cur))
		}
	}

	switch action {
	case "status":
		fmt.Printf("迁移目录: %s\n", dir)
		return exitOK

	case "up":
		if dryRun {
			fmt.Printf("dry-run: 将执行 %d 个迁移文件（%s）\n", pendingUpCount(dir, cur), dir)
			return exitOK
		}
		before := cur
		err := mg.Up()
		after, dirtyAfter, verr := currentVersion(mg)
		if verr != nil {
			fmt.Fprintf(os.Stderr, "读取迁移后版本失败: %v\n", verr)
			return exitConnect
		}
		switch {
		case errors.Is(err, migrate.ErrNoChange):
			fmt.Printf("已是最新版本 %s，无变更\n", versionText(after))
			return exitOK
		case err != nil:
			fmt.Fprintf(os.Stderr, "迁移失败（版本 %s → %s）: %v\n", versionText(before), versionText(after), err)
			if dirtyAfter {
				return exitDirty
			}
			return exitMigrateFail
		}
		fmt.Printf("迁移完成: %s → %s\n", versionText(before), versionText(after))
		return exitOK

	case "force":
		return runMigrateForce(mg, rest, cur, dirty, confirm)

	default: // down
		if !confirm {
			fmt.Fprintln(os.Stderr, "down 会回滚 schema，必须显式传 --yes")
			return exitUsage
		}
		steps := 1
		if v := flagValue(rest, "--steps", ""); v != "" {
			if _, serr := fmt.Sscanf(v, "%d", &steps); serr != nil || steps <= 0 {
				fmt.Fprintf(os.Stderr, "--steps 必须是正整数: %q\n", v)
				return exitUsage
			}
		}
		// **只判定「本次要回滚的那几步」**，不是「历史上是否有过财务迁移」。
		// 旧写法扫描全部已应用的 finance 文件，而 000001_init_finance 从第一期
		// 起就存在——于是任何回滚（哪怕目标是 000042/000044）都被拒绝，
		// 与 docs/deployment/rollback.md 承诺的「非财务域可回滚」直接矛盾。
		if hit := financeFilesInRange(dir, cur, steps); len(hit) > 0 {
			fmt.Fprintf(os.Stderr, "拒绝回滚：本次回滚范围涉及财务域迁移（红线）: %s\n", strings.Join(hit, ", "))
			return exitForbidden
		}
		err := mg.Steps(-steps)
		after, _, verr := currentVersion(mg)
		if verr != nil {
			fmt.Fprintf(os.Stderr, "读取迁移后版本失败: %v\n", verr)
			return exitConnect
		}
		switch {
		case errors.Is(err, migrate.ErrNoChange):
			fmt.Printf("无可回滚的迁移（当前 %s）\n", versionText(after))
			return exitOK
		case err != nil:
			fmt.Fprintf(os.Stderr, "回滚失败（当前 %s）: %v\n", versionText(after), err)
			return exitMigrateFail
		}
		fmt.Printf("回滚完成: %s → %s\n", versionText(cur), versionText(after))
		return exitOK
	}
}

// runMigrateForce 实现 `etl migrate force --version N --yes`。
//
// # 为什么必须有它
//
// 此前 `dirty` 分支打印「请人工核对后执行 force」，但**二进制里根本没有
// force 子命令**，服务器上也没有 migrate CLI。于是「某次 up 中途失败 →
// dirty=1」就是死路：既不能继续 up，也不能 down（dirty 会在任何操作前拒绝），
// 只能人工直连 MySQL 改 schema_migrations —— 而这正是本文件刻意避免的
// 「运维自己拼 SQL」。
//
// # 为什么不自动 force
//
// force 只改 `schema_migrations` 的版本号与 dirty 位，**不执行任何 SQL**。
// 如果在 schema 实际处于中间态时 force，后续 up 会跳过已失败的那一步，
// 让库停在「既非旧版也非新版」的状态。因此：
//   - 必须显式 `--yes`（与 down 同口径）；
//   - 必须显式 `--version`，**不提供任何默认值**——猜一个版本比拒绝更危险；
//   - dirty=false 时也允许（用于「版本号需要人工校正」的场景），但打印提醒。
func runMigrateForce(c *connector, rest []string, cur int, dirty, confirm bool) int {
	if !confirm {
		fmt.Fprintln(os.Stderr, "force 会直接改写 schema_migrations，必须显式传 --yes")
		return exitUsage
	}
	raw := flagValue(rest, "--version", "")
	if raw == "" {
		// **不给默认值**：force 到一个猜出来的版本会让后续 up 静默跳过
		// 已失败的迁移。宁可报错让人明确指定。
		fmt.Fprintln(os.Stderr, "force 必须显式指定 --version N（-1 表示无版本）")
		return exitUsage
	}
	var target int
	if _, serr := fmt.Sscanf(raw, "%d", &target); serr != nil {
		fmt.Fprintf(os.Stderr, "--version 必须是整数: %q\n", raw)
		return exitUsage
	}
	if target < -1 {
		fmt.Fprintf(os.Stderr, "--version 不得小于 -1: %d\n", target)
		return exitUsage
	}
	// 参数校验全部通过后才触碰迁移器：校验失败不该依赖连接状态。
	if c == nil || c.m == nil {
		fmt.Fprintln(os.Stderr, "迁移器未初始化")
		return exitConnect
	}
	mg := c.m

	fmt.Printf("强制设置版本: %s → %s（dirty=%v）\n", versionText(cur), versionText(target), dirty)
	if !dirty {
		fmt.Fprintln(os.Stderr, "提醒：数据库当前不是 dirty，force 仅用于人工校正版本号")
	}
	if ferr := mg.Force(target); ferr != nil {
		fmt.Fprintf(os.Stderr, "force 失败: %v\n", ferr)
		return exitMigrateFail
	}
	after, dirtyAfter, verr := currentVersion(c)
	if verr != nil {
		fmt.Fprintf(os.Stderr, "读取 force 后版本失败: %v\n", verr)
		return exitConnect
	}
	fmt.Printf("force 完成: 版本 %s dirty=%v\n", versionText(after), dirtyAfter)
	if dirtyAfter {
		fmt.Fprintln(os.Stderr, "警告：force 后仍为 dirty，请人工核对 schema_migrations")
		return exitDirty
	}
	return exitOK
}

// connector 把 migrate 实例与底层连接池放在一起关闭。
type connector struct {
	m  *migrate.Migrate
	db *sql.DB
}

func (c *connector) Up() error         { return c.m.Up() }
func (c *connector) Steps(n int) error { return c.m.Steps(n) }

func (c *connector) Close() error {
	srcErr, dbErr := c.m.Close()
	return errors.Join(srcErr, dbErr)
}

// openMigrator 建立 golang-migrate 实例。
//
// DSN 用 config.DBConfig.DSN()（multiStatements=true）：一个 .up.sql 里
// 有多条 DDL，缺这个参数第二条语句就报语法错误。
func openMigrator(ctx context.Context, cfg *config.DBConfig, dir string) (*connector, error) {
	src, err := iofs.New(os.DirFS(dir), ".")
	if err != nil {
		return nil, fmt.Errorf("加载迁移目录 %s 失败: %w", dir, err)
	}

	db, err := sql.Open("mysql", cfg.DSN())
	if err != nil {
		return nil, fmt.Errorf("打开数据库连接失败: %w", err)
	}
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if perr := db.PingContext(pingCtx); perr != nil {
		_ = db.Close()
		return nil, fmt.Errorf("数据库不可达: %w", perr)
	}

	drv, err := migratemysql.WithInstance(db, &migratemysql.Config{
		DatabaseName:    cfg.Name,
		MigrationsTable: migratemysql.DefaultMigrationsTable,
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("初始化 mysql driver 失败: %w", err)
	}

	m, err := migrate.NewWithInstance("iofs", src, "mysql", drv)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("构造迁移器失败: %w", err)
	}
	return &connector{m: m, db: db}, nil
}

// currentVersion 返回当前版本（无迁移时为 -1）。
func currentVersion(c *connector) (version int, dirty bool, err error) {
	v, dirty, err := c.m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return -1, false, nil
	}
	if err != nil {
		return -1, false, err
	}
	// 迁移版本号来自文件名的 6 位数字，不可能超过 int 上界；
	// 仍显式定义上界检查，避免将来文件命名变更引入静默溢出。
	const maxMigrationVersion = 1 << 30
	if v > maxMigrationVersion {
		return -1, false, fmt.Errorf("迁移版本号 %d 超出支持范围", v)
	}
	return int(v), dirty, nil
}

func versionText(v int) string {
	if v < 0 {
		return "(none)"
	}
	return fmt.Sprintf("%d", v)
}

// defaultMigrationsDir 返回默认迁移目录：优先 <etl 所在目录>/db/migrations
// （Dockerfile 与 deploy.sh 分发的位置），退回当前工作目录下的 db/migrations。
func defaultMigrationsDir() string {
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "db", "migrations")
		if st, serr := os.Stat(cand); serr == nil && st.IsDir() {
			return cand
		}
	}
	return filepath.Join("db", "migrations")
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name {
			return true
		}
	}
	return false
}

// flagValue 支持 --key value 与 --key=value 两种写法。
func flagValue(args []string, key, def string) string {
	for i, a := range args {
		if a == key && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(a, key+"=") {
			return strings.TrimPrefix(a, key+"=")
		}
	}
	return def
}

// migrationFiles 返回目录下全部 .up.sql / .down.sql 文件名（升序）。
func migrationFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasSuffix(n, ".up.sql") || strings.HasSuffix(n, ".down.sql") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// pendingUpCount 估算 dry-run 会执行多少个 up 迁移（按文件编号 > 当前版本）。
func pendingUpCount(dir string, current int) int {
	n := 0
	for _, f := range migrationFiles(dir) {
		if !strings.HasSuffix(f, ".up.sql") {
			continue
		}
		if versionOf(f) > current {
			n++
		}
	}
	return n
}

// financeFilesInRange 返回「已应用且属于财务域」的迁移文件（down 的红线闸）。
//
// 只拦财务域：其它域的回滚由 runbook 判断。这比「一律禁止 down」更可控，
// 也守住了硬约束里唯一被点名的一类表。
func financeFilesInRange(dir string, current, steps int) []string {
	// 回滚 N 步 = 把当前版本及其之前的 N 个**已应用**版本回掉。
	// 用「版本区间」而不是「文件个数」：迁移编号可能不连续（000002 之后
	// 跳到 000010），按文件数会少算或越过边界。
	lowest := rollbackFloor(dir, current, steps)
	if lowest < 0 {
		return nil
	}
	var hit []string
	for _, f := range migrationFiles(dir) {
		if !strings.HasSuffix(f, ".up.sql") {
			continue
		}
		v := versionOf(f)
		if v < lowest || v > current {
			continue
		}
		lower := strings.ToLower(f)
		for _, marker := range financeMigrationMarkers {
			if strings.Contains(lower, marker) {
				hit = append(hit, f)
				break
			}
		}
	}
	return hit
}

// rollbackFloor 返回「回滚 steps 步」时最低要回滚到的版本号；无回滚返回 -1。
//
// 把已应用的 up 版本降序排列，取第 steps 个（1-based）：它就是要被回滚的
// 最早版本。steps 超过已应用数量时取最小版本（回滚到空库）。
func rollbackFloor(dir string, current, steps int) int {
	if steps <= 0 || current < 0 {
		return -1
	}
	var applied []int
	seen := map[int]struct{}{}
	for _, f := range migrationFiles(dir) {
		if !strings.HasSuffix(f, ".up.sql") {
			continue
		}
		v := versionOf(f)
		if v <= 0 || v > current {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		applied = append(applied, v)
	}
	if len(applied) == 0 {
		return -1
	}
	sort.Sort(sort.Reverse(sort.IntSlice(applied)))
	if steps >= len(applied) {
		return applied[len(applied)-1]
	}
	return applied[steps-1]
}

// versionOf 从 000002_finance_idempotency.up.sql 取 2；解析失败返回 -1。
func versionOf(name string) int {
	i := strings.Index(name, "_")
	if i <= 0 {
		return -1
	}
	v := 0
	for _, c := range name[:i] {
		if c < '0' || c > '9' {
			return -1
		}
		v = v*10 + int(c-'0')
	}
	return v
}
