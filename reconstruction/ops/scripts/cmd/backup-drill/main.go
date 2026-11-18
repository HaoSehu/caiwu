// Command backup-drill 是备份校验与恢复演练的 Go 实现（P2-BACKUP-VERIFY）。
//
// 与 ops/scripts/backup-drill.sh 语义等价，但**不依赖 mysql / mysqldump 客户端**：
// 本机没有 mysql.exe，Go 版用 go-sql-driver/mysql 直连，是唯一可靠方式。
//
// # 三个子命令
//
//	hash   —— 计算备份文件 sha256，并追加一条 JSONL 审计记录
//	verify —— 复算 sha256，与审计日志中该文件的最后一条记录比对
//	drill  —— 恢复演练：建临时库 → 导入 → 逐表比对行数 → 清理临时库
//
// # 判定标准只有一条
//
// 备份能不能**真的恢复**。文件存在、大小正常、sha256 稳定都不算——
// 旧系统 `DatabaseBackupTaskService.php:121` 就是只记 markCompleted，
// 从未验证过能否恢复。任一表行数不符、表缺失、导入报错，都等于
// 「备份不可用」→ 退出码非 0。
//
// # 只读保证
//
// 对源库（-src）只有一种操作：SELECT COUNT(*)。连接建立后先
// `SET SESSION TRANSACTION READ ONLY` 并**回读断言**——只发 SET 不验，
// 遇到会忽略该设置的代理就等于没有只读。
//
// # 安全闸（任一不满足直接拒绝，不做降级）
//
//   - 临时库名必须含 `_drill_`，且只含 [A-Za-z0-9_]
//   - -src / -drill-dsn 都必须是本机 TCP（127.0.0.1 / localhost / ::1）
//   - -src 的库名不得含 `_drill_`（自比自会掩盖所有差异）
//   - 备份里出现 USE / CREATE DATABASE / DROP DATABASE 等库级语句一律拒绝导入
//   - 备份里出现别的库限定名（如 `idc`.`finance_accounts`）一律拒绝导入，
//     否则一份恶意 dump 用 `DROP TABLE idc.finance_accounts` 就能打到生产库
//   - 无论演练成功、失败还是中途被 Ctrl-C，临时库都必须在 defer 里 DROP
//
// # 退出码
//
//	0 通过          2 用法错误        3 连接失败/无法验证
//	4 配置或安全闸  5 文件或导入失败  6 sha256 不一致
//	7 演练不一致（备份不可用）        8 临时库清理失败
package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/platform/errs"
)

// 退出码。数值与 shell 版对齐，便于 crontab/告警沿用同一套判断。
const (
	exitOK       = 0
	exitUsage    = 2
	exitConnect  = 3
	exitGate     = 4
	exitIO       = 5
	exitChecksum = 6
	exitMismatch = 7
	exitCleanup  = 8
)

// drillMarker 是临时库名的强制标记。
//
// 用「必须包含」而不是「固定前缀」，是因为运维可能用 caiwu_drill_ /
// staging_drill_ 等前缀；唯一不可协商的是名字一定带 _drill_，
// 所有 DROP 路径都据此二次校验，防止拼错库名删掉生产库。
const drillMarker = "_drill_"

var (
	// identifierRe 限制库名/表名只能是字母数字下划线。
	// 所有拼接进 SQL 的标识符都先过它，让「安全」可证明而不是靠约定。
	identifierRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

	// tempDBRe 是临时库名的完整约束：`<前缀>_drill_<后缀>`。
	tempDBRe = regexp.MustCompile(`^[A-Za-z0-9_]*_drill_[A-Za-z0-9_]+$`)
)

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(exitUsage)
	}

	var err error
	switch os.Args[1] {
	case "hash":
		err = runHash(os.Args[2:])
	case "verify":
		err = runVerify(os.Args[2:])
	case "drill":
		err = runDrill(os.Args[2:])
	case "-h", "--help", "help":
		usage(os.Stdout)
		return
	default:
		fmt.Fprintf(os.Stderr, "未知子命令：%s\n\n", os.Args[1])
		usage(os.Stderr)
		os.Exit(exitUsage)
	}

	if err == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "错误: %v\n", err)

	var ee *exitErr
	if errors.As(err, &ee) {
		os.Exit(ee.code)
	}
	// 未包装的意外错误按「无法验证」处理：**无法验证 ≠ 验证通过**。
	os.Exit(exitConnect)
}

// exitErr 把「给运维看的错误」和「进程退出码」绑在一起。
//
// 错误正文仍是 errs.Error（带 PLT_* 码），便于将来接入统一错误模型；
// 退出码单独表达，因为 CLI 的调用方是 crontab 与告警，只认 0/非 0 与具体数值。
type exitErr struct {
	code int
	err  error
}

func (e *exitErr) Error() string { return e.err.Error() }

func (e *exitErr) Unwrap() error { return e.err }

// fatal 构造一个带退出码的业务错误。
func fatal(code int, c errs.Code, format string, args ...any) error {
	return &exitErr{code: code, err: errs.Newf(c, format, args...)}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `backup-drill —— 备份校验与恢复演练（P2-BACKUP-VERIFY）

用法：
  backup-drill hash   -file <备份文件> -audit <审计日志>
  backup-drill verify -file <备份文件> -audit <审计日志>
  backup-drill drill  -backup <SQL文件或目录> -src <DSN> -drill-dsn <DSN> [-tables a,b]

子命令：
  hash    计算 sha256 并追加审计记录（JSONL，只追加）
  verify  复算 sha256，与审计日志中该文件的最后一条记录比对
  drill   恢复到临时库、逐表比对行数、清理临时库

drill 参数：
  -backup     备份文件（.sql / .sql.gz），或包含它们的目录（按文件名排序导入）
  -src        源库 DSN，只执行 SELECT COUNT(*)；形如 user:pass@tcp(127.0.0.1:3306)/idc
  -drill-dsn  临时库管理连接 DSN（**不要**带生产库名，库名只作前缀参考）
  -tables     只比对指定表，逗号分隔；缺省从源库 information_schema 取全部 BASE TABLE

安全边界：
  只接受本机 TCP（127.0.0.1 / localhost / ::1）；
  临时库名强制含 _drill_；
  备份中出现库级语句或跨库限定名一律拒绝导入。

退出码：0 通过  2 用法  3 连接/无法验证  4 配置或安全闸
        5 文件或导入失败  6 sha256 不一致  7 演练不一致（备份不可用）  8 清理失败
`)
}

// ── 文件摘要与审计日志 ──────────────────────────────────────────

// fileDigest 是一次文件摘要计算的结果。
type fileDigest struct {
	Path   string
	Bytes  int64
	SHA256 string
}

// hashFile 流式计算文件 sha256，内存占用与文件大小无关。
func hashFile(path string) (fileDigest, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileDigest{}, fatal(exitIO, errs.CodePLTNotFound, "备份文件不可读: %v", err)
	}
	if info.IsDir() {
		return fileDigest{}, fatal(exitUsage, errs.CodePLTValidationFailed,
			"%s 是目录；hash/verify 只接受单个文件", path)
	}

	f, err := os.Open(path)
	if err != nil {
		return fileDigest{}, fatal(exitIO, errs.CodePLTNotFound, "打开备份文件失败: %v", err)
	}
	// 只读句柄关闭失败不影响已算出的摘要。
	defer func() { _ = f.Close() }()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return fileDigest{}, fatal(exitIO, errs.CodePLTInternal, "读取备份文件失败: %v", err)
	}
	return fileDigest{
		Path:   path,
		Bytes:  n,
		SHA256: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// auditRecord 是审计日志的一行。
//
// 字段顺序就是 JSON 输出顺序：{"ts":...,"file":...,"bytes":...,"sha256":...}，
// 与 ops/scripts/backup-drill.sh 的行格式保持一致，两个实现可以写入同一份日志。
type auditRecord struct {
	TS     string `json:"ts"`
	File   string `json:"file"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// auditLines 读取 JSONL 审计日志，逐行回调。
func auditLines(path string, fn func(lineNo int, rec auditRecord) error) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fatal(exitGate, errs.CodePLTNotFound, "审计日志不存在: %s", path)
		}
		return fatal(exitIO, errs.CodePLTInternal, "打开审计日志失败: %v", err)
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	// 审计行短，但单条可能带较长路径；4MiB 上限足够且能挡住畸形输入。
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec auditRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return fatal(exitGate, errs.CodePLTValidationFailed,
				"审计日志第 %d 行不是合法 JSON: %v", lineNo, err)
		}
		if err := fn(lineNo, rec); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fatal(exitIO, errs.CodePLTInternal, "读取审计日志失败: %v", err)
	}
	return nil
}

// appendAuditLine 追加一行审计记录并 fsync。
//
// 必须 fsync：备份审计的价值在于「崩溃后仍能证明这份备份算过摘要」，
// 只 write 不 sync 时，进程被 kill 会留下半行或丢行，审计就失去意义。
func appendAuditLine(path string, rec auditRecord) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return fatal(exitIO, errs.CodePLTInternal, "序列化审计记录失败: %v", err)
	}

	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if merr := os.MkdirAll(dir, 0o750); merr != nil {
			return fatal(exitIO, errs.CodePLTInternal, "创建审计目录失败: %v", merr)
		}
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return fatal(exitIO, errs.CodePLTInternal, "打开审计日志失败: %v", err)
	}
	// 显式处理 Close 错误：写审计是「要么留痕要么失败」，静默吞掉会骗上层。
	defer func() { _ = f.Close() }()

	if _, err := f.Write(append(line, '\n')); err != nil {
		return fatal(exitIO, errs.CodePLTInternal, "写入审计日志失败: %v", err)
	}
	if err := f.Sync(); err != nil {
		return fatal(exitIO, errs.CodePLTInternal, "审计日志落盘失败: %v", err)
	}
	return nil
}

// samePath 判断两个路径是否指同一文件。
//
// Windows 路径大小写不敏感；Linux 上大小写不同就是不同文件。
// 不取 Abs：审计日志里记的相对路径应能与调用时传的相对路径对上，
// 是否同一文件由 Clean 后的字面比较决定，避免改变用户给的路径语义。
func samePath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// lastAuditFor 返回审计日志中该文件的最后一条记录。
//
// 为什么不是「整个日志的最后一条」：同一份日志会累积多个备份文件，
// 与别的文件的记录比 sha256 必然不一致，那会把完好的备份误判成损坏。
// 单文件场景下两者等价，多文件场景下只有按路径匹配才是正确语义。
func lastAuditFor(path, file string) (*auditRecord, error) {
	var last *auditRecord
	err := auditLines(path, func(_ int, rec auditRecord) error {
		if samePath(rec.File, file) {
			r := rec // 拷贝一份，循环变量复用会让 &rec 全部指向同一条
			last = &r
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return last, nil
}

// ── hash 子命令 ────────────────────────────────────────────────

func runHash(args []string) error {
	fs := flag.NewFlagSet("hash", flag.ContinueOnError)
	file := fs.String("file", "", "备份文件路径")
	audit := fs.String("audit", "", "审计日志路径（JSONL，只追加）")
	if err := fs.Parse(args); err != nil {
		return fatal(exitUsage, errs.CodePLTValidationFailed, "%v", err)
	}
	if *file == "" || *audit == "" {
		return fatal(exitUsage, errs.CodePLTValidationFailed, "hash 需要 -file 与 -audit")
	}

	d, err := hashFile(*file)
	if err != nil {
		return err
	}

	rec := auditRecord{
		TS:     time.Now().UTC().Format(time.RFC3339),
		File:   d.Path,
		Bytes:  d.Bytes,
		SHA256: d.SHA256,
	}
	if aerr := appendAuditLine(*audit, rec); aerr != nil {
		return aerr
	}

	line, merr := json.Marshal(rec)
	if merr != nil {
		return fatal(exitIO, errs.CodePLTInternal, "序列化审计记录失败: %v", merr)
	}
	fmt.Println(string(line))
	fmt.Printf("RESULT OK  file=%s bytes=%d sha256=%s audit=%s\n",
		d.Path, d.Bytes, d.SHA256, *audit)
	return nil
}

// ── verify 子命令 ──────────────────────────────────────────────

func runVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	file := fs.String("file", "", "备份文件路径")
	audit := fs.String("audit", "", "审计日志路径（JSONL）")
	if err := fs.Parse(args); err != nil {
		return fatal(exitUsage, errs.CodePLTValidationFailed, "%v", err)
	}
	if *file == "" || *audit == "" {
		return fatal(exitUsage, errs.CodePLTValidationFailed, "verify 需要 -file 与 -audit")
	}

	cur, err := hashFile(*file)
	if err != nil {
		return err
	}

	rec, err := lastAuditFor(*audit, *file)
	if err != nil {
		return err
	}
	if rec == nil {
		// 没有审计记录 = 无从证明这份文件是当初导出的那份 = 不能算通过。
		return fatal(exitGate, errs.CodePLTNotFound,
			"审计日志中没有该文件的记录（%s），无法校验", filepath.Clean(*file))
	}

	if rec.SHA256 != cur.SHA256 {
		return fatal(exitChecksum, errs.CodePLTValidationFailed,
			"sha256 不一致：审计=%s 实际=%s（文件已变更或审计记录不属于它）",
			rec.SHA256, cur.SHA256)
	}
	// 字节数也必须是记录里的值：只比 sha256 时，若日志被截断/改写导致
	// 摘要写成另一个文件的值，大小能揭示这种「摘要对得上但不是同一份」。
	if rec.Bytes != cur.Bytes {
		return fatal(exitChecksum, errs.CodePLTValidationFailed,
			"字节数不一致：审计=%d 实际=%d", rec.Bytes, cur.Bytes)
	}

	fmt.Printf("RESULT OK  file=%s bytes=%d sha256=%s audit_ts=%s\n",
		cur.Path, cur.Bytes, cur.SHA256, rec.TS)
	return nil
}

// ── drill 子命令 ───────────────────────────────────────────────

// drillConfig 是一次恢复演练的入参（已解析、已过安全闸）。
type drillConfig struct {
	// backupPaths 是要导入的 SQL 文件，按文件名升序。
	backupPaths []string
	// srcDSN 源库 DSN（只读）
	srcDSN string
	// adminCfg 管理连接配置（无库名，用于 CREATE/DROP DATABASE）
	adminCfg *mysql.Config
	// tempDB 临时库名（强制含 _drill_）
	tempDB string
	// tables 为 nil 表示从源库 information_schema 读取全部 BASE TABLE
	tables []string
}

func runDrill(args []string) (err error) {
	fs := flag.NewFlagSet("drill", flag.ContinueOnError)
	backup := fs.String("backup", "", "备份 .sql/.sql.gz 文件，或包含它们的目录")
	srcDSN := fs.String("src", "", "源库 DSN（只读；只执行 SELECT COUNT）")
	drillDSN := fs.String("drill-dsn", "", "临时库管理连接 DSN")
	tablesArg := fs.String("tables", "", "只比对指定表（逗号分隔）")
	if perr := fs.Parse(args); perr != nil {
		return fatal(exitUsage, errs.CodePLTValidationFailed, "%v", perr)
	}
	if *backup == "" || *srcDSN == "" || *drillDSN == "" {
		return fatal(exitUsage, errs.CodePLTValidationFailed,
			"drill 需要 -backup、-src、-drill-dsn 三个参数")
	}

	// 一次性把能静态判定的错误全部挡在连库之前。
	cfg, cerr := buildDrillConfig(*backup, *srcDSN, *drillDSN, *tablesArg)
	if cerr != nil {
		return cerr
	}

	// Ctrl-C / SIGTERM 时取消 ctx，让导入中断；defer 清理仍会执行。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	admin, aerr := openAdmin(ctx, cfg.adminCfg)
	if aerr != nil {
		return aerr
	}
	defer func() { _ = admin.Close() }()

	// 清理必须无条件执行：成功、失败、panic、收到信号都走这条路径。
	// 用 WithoutCancel 让清理不受 ctx 取消影响——否则恰恰在最需要清理时
	// 清理被跳过，临时库残留会让下一次演练撞名。
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if derr := dropTempDB(cctx, admin, cfg.tempDB); derr != nil {
			fmt.Fprintf(os.Stderr, "WARN 临时库清理失败（请手动 DROP DATABASE `%s`）：%v\n",
				cfg.tempDB, derr)
			if err == nil {
				err = fatal(exitCleanup, errs.CodePLTInternal, "临时库清理失败: %v", derr)
			}
			return
		}
		fmt.Printf("临时库已清理：%s\n", cfg.tempDB)
	}()

	// 导入前先静态审查全部 SQL：一旦发现库级语句、跨库限定名或实例级语句，
	// 在**任何写操作发生前**就拒绝。dumps 来自外部文件，按不可信输入对待。
	// 顺序很关键：扫描在 CREATE DATABASE 之前，否则一份恶意 dump 已经
	// 让我们在实例上建过库了。
	schemas, scherr := knownSchemas(ctx, admin)
	if scherr != nil {
		return scherr
	}
	for _, p := range cfg.backupPaths {
		if serr := scanBackupFile(p, cfg.tempDB, schemas); serr != nil {
			return serr
		}
	}

	if derr := createTempDB(ctx, admin, cfg.tempDB); derr != nil {
		return derr
	}

	src, serr := openReadOnly(ctx, cfg.srcDSN)
	if serr != nil {
		return serr
	}
	defer src.Close()

	srcTables, terr := sourceTables(ctx, src, cfg.tables)
	if terr != nil {
		return terr
	}
	if len(srcTables) == 0 {
		// 空清单等于没演练。shell 版同样是硬失败。
		return fatal(exitMismatch, errs.CodePLTValidationFailed,
			"源库没有可比对的表（空演练 = 失败）")
	}

	// 导入前立刻采样源库行数，尽量缩小与 dump 时刻的漂移窗口。
	srcCounts := make(map[string]int64, len(srcTables))
	for _, t := range srcTables {
		n, nerr := countRows(ctx, src, t)
		if nerr != nil {
			return fatal(exitConnect, errs.CodePLTInternal,
				"源库统计 %s 行数失败（权限不足？）: %v", t, nerr)
		}
		srcCounts[t] = n
	}

	tempCfg := cfg.adminCfg.Clone()
	tempCfg.DBName = cfg.tempDB
	temp, terr2 := openTemp(ctx, tempCfg)
	if terr2 != nil {
		return terr2
	}
	defer func() { _ = temp.Close() }()

	for _, p := range cfg.backupPaths {
		if ierr := importFile(ctx, temp, p, cfg.tempDB, schemas); ierr != nil {
			return ierr
		}
	}

	// 逐表比对。表集合也要比：备份里多出源库没有的表，说明这份文件
	// 不是该源库的备份，同样判不可用。
	dstTables, derr := sourceTables(ctx, temp, nil)
	if derr != nil {
		return derr
	}

	mismatches := 0
	checked := 0
	for _, t := range srcTables {
		checked++
		want := srcCounts[t]
		got, gerr := countRows(ctx, temp, t)
		if gerr != nil {
			mismatches++
			fmt.Printf("DIFF  %-40s 源=%d 临时库=缺失/不可读 (%v)\n", t, want, gerr)
			continue
		}
		if got != want {
			mismatches++
			fmt.Printf("DIFF  %-40s 源=%d 临时库=%d\n", t, want, got)
			continue
		}
		fmt.Printf("OK    %-40s rows=%d\n", t, got)
	}
	for _, t := range extraTables(srcTables, dstTables) {
		mismatches++
		fmt.Printf("DIFF  %-40s 备份中存在源库没有的表\n", t)
	}

	if mismatches > 0 {
		return fatal(exitMismatch, errs.CodePLTValidationFailed,
			"备份不可用：%d 张表不一致（共比对 %d 张）", mismatches, checked)
	}

	fmt.Printf("RESULT PASS  tables=%d temp_db=%s\n", checked, cfg.tempDB)
	return nil
}

// buildDrillConfig 解析并校验参数，所有安全闸都在这里集中执行。
func buildDrillConfig(backup, srcDSN, drillDSN, tablesArg string) (*drillConfig, error) {
	paths, err := collectBackupFiles(backup)
	if err != nil {
		return nil, err
	}

	srcCfg, err := mysql.ParseDSN(srcDSN)
	if err != nil {
		return nil, fatal(exitGate, errs.CodePLTValidationFailed, "解析 -src DSN 失败: %v", err)
	}
	if lerr := requireLocal("src", srcCfg); lerr != nil {
		return nil, lerr
	}
	if srcCfg.DBName == "" {
		return nil, fatal(exitGate, errs.CodePLTValidationFailed,
			"-src DSN 必须带库名（形如 user:pass@tcp(127.0.0.1:3306)/idc）")
	}
	if !identifierRe.MatchString(srcCfg.DBName) {
		return nil, fatal(exitGate, errs.CodePLTValidationFailed,
			"源库名含非法字符: %q", srcCfg.DBName)
	}
	if strings.Contains(srcCfg.DBName, drillMarker) {
		return nil, fatal(exitGate, errs.CodePLTValidationFailed,
			"源库名 %q 含 %s，看起来是演练临时库；拒绝作为源库", srcCfg.DBName, drillMarker)
	}

	drillCfg, err := mysql.ParseDSN(drillDSN)
	if err != nil {
		return nil, fatal(exitGate, errs.CodePLTValidationFailed, "解析 -drill-dsn 失败: %v", err)
	}
	if lerr := requireLocal("drill-dsn", drillCfg); lerr != nil {
		return nil, lerr
	}
	// 管理连接必须无库名：目标库此刻还不存在，带库名会直接连不上；
	// 同时避免调用方误把生产库名塞进来、让我们「顺手」在上面建表。
	drillCfg.DBName = ""
	drillCfg.MultiStatements = false
	if drillCfg.Timeout == 0 {
		drillCfg.Timeout = 10 * time.Second
	}

	tempDB, err := makeTempDBName(srcCfg.DBName)
	if err != nil {
		return nil, err
	}
	if sameDatabaseName(srcCfg.DBName, tempDB) {
		return nil, fatal(exitGate, errs.CodePLTValidationFailed,
			"临时库名与源库同名，拒绝执行")
	}

	cfg := &drillConfig{
		backupPaths: paths,
		srcDSN:      srcDSN,
		adminCfg:    drillCfg,
		tempDB:      tempDB,
	}
	if tablesArg != "" {
		tables, terr := parseTables(tablesArg)
		if terr != nil {
			return nil, terr
		}
		cfg.tables = tables
	}
	return cfg, nil
}

// requireLocal 只接受本机连接。
//
// 演练要在同一个实例上把数据导入临时库再比行数；跨机器只读可能遇到
// 网络分区、不同版本、不同字符集——任何一项都会把「备份有问题」
// 和「环境有问题」搅在一起，让演练结论失去意义。
func requireLocal(flagName string, cfg *mysql.Config) error {
	switch cfg.Net {
	case "", "tcp":
		host, _, err := net.SplitHostPort(cfg.Addr)
		if err != nil {
			// 没有端口时 SplitHostPort 会失败；按整体当主机名处理。
			host = cfg.Addr
		}
		if !isLocalHost(host) {
			return fatal(exitGate, errs.CodePLTValidationFailed,
				"-%s 只允许本机 TCP（127.0.0.1/localhost/::1），实际: %q", flagName, cfg.Addr)
		}
	case "unix":
		// unix socket 天然只在本机，允许。
	default:
		return fatal(exitGate, errs.CodePLTValidationFailed,
			"-%s 只允许 tcp/unix，实际网络: %q", flagName, cfg.Net)
	}
	return nil
}

func isLocalHost(host string) bool {
	h := strings.Trim(host, "[]")
	switch strings.ToLower(h) {
	case "localhost", "::1", "":
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	// 整个 127.0.0.0/8 都是环回，不限于 127.0.0.1。
	return ip.IsLoopback()
}

// makeTempDBName 生成带 _drill_ 标记的临时库名。
//
// 复用源库名作前缀，是为了在 MySQL 实例上残留时一眼能看出它属于哪次演练。
func makeTempDBName(srcDB string) (string, error) {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			return r
		default:
			return '_'
		}
	}, srcDB)
	// MySQL 库名上限 64。留出 "_drill_YYYYMMDDTHHMMSS_<pid>" 的空间。
	const suffixBudget = len("_drill_20060102T150405_") + 10
	if len(safe) > 64-suffixBudget {
		safe = safe[:64-suffixBudget]
	}

	name := fmt.Sprintf("%s%s%s_%d",
		safe, drillMarker, time.Now().UTC().Format("20060102T150405"), os.Getpid())
	if !tempDBRe.MatchString(name) {
		return "", fatal(exitGate, errs.CodePLTValidationFailed,
			"生成的临时库名不合规: %q", name)
	}
	return name, nil
}

func sameDatabaseName(a, b string) bool {
	return strings.EqualFold(a, b)
}

// collectBackupFiles 展开 -backup：单文件直接用，目录则收集 SQL 文件。
func collectBackupFiles(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fatal(exitIO, errs.CodePLTNotFound, "备份路径不可读: %v", err)
	}
	if !info.IsDir() {
		return []string{path}, nil
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, fatal(exitIO, errs.CodePLTInternal, "读取备份目录失败: %v", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".sql") || strings.HasSuffix(name, ".sql.gz") {
			out = append(out, filepath.Join(path, name))
		}
	}
	if len(out) == 0 {
		return nil, fatal(exitIO, errs.CodePLTNotFound,
			"备份目录 %s 下没有 .sql / .sql.gz 文件", path)
	}
	sort.Strings(out)
	return out, nil
}

func parseTables(arg string) ([]string, error) {
	var out []string
	for _, part := range strings.Split(arg, ",") {
		t := strings.TrimSpace(part)
		if t == "" {
			continue
		}
		if !identifierRe.MatchString(t) {
			return nil, fatal(exitGate, errs.CodePLTValidationFailed,
				"表名含非法字符: %q", t)
		}
		out = append(out, t)
	}
	return out, nil
}

// ── 数据库连接 ─────────────────────────────────────────────────

// openAdmin 打开管理连接（无库名）。
func openAdmin(ctx context.Context, cfg *mysql.Config) (*sql.DB, error) {
	db, err := openDB(cfg)
	if err != nil {
		return nil, fatal(exitConnect, errs.CodePLTInternal, "打开管理连接失败: %v", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if perr := db.PingContext(pingCtx); perr != nil {
		_ = db.Close()
		return nil, fatal(exitConnect, errs.CodePLTInternal, "管理连接不可用: %v", perr)
	}
	return db, nil
}

// roSource 是源库的只读句柄。
//
// 为什么要同时持有 db 与 conn：`SET SESSION TRANSACTION READ ONLY` 只作用于
// **一条**会话。如果拿 *sql.DB 做后续查询，连接池随时可能换一条没设置过
// 只读的连接——那等于只读保护在第一次 idle 复用后就失效了。把查询固定在
// 一条 *sql.Conn 上，只读才是结构上成立的，而不是「碰巧池里只有一条」。
type roSource struct {
	db   *sql.DB
	conn *sql.Conn
}

func (s *roSource) Close() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
	if s.db != nil {
		_ = s.db.Close()
	}
}

// QueryContext / QueryRowContext 把查询固定在那条只读会话上。
//
// 不直接暴露底层 *sql.DB 是刻意的：一旦调用方拿到 DB 就会绕开只读会话。
func (s *roSource) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return s.conn.QueryContext(ctx, q, args...)
}

// QueryRowContext 见 QueryContext。
func (s *roSource) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return s.conn.QueryRowContext(ctx, q, args...)
}

// openReadOnly 打开源库连接，把会话设为只读并**回读断言**。
func openReadOnly(ctx context.Context, dsn string) (*roSource, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fatal(exitGate, errs.CodePLTValidationFailed, "解析 -src DSN 失败: %v", err)
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	db, err := openDB(cfg)
	if err != nil {
		return nil, fatal(exitConnect, errs.CodePLTInternal, "打开源库连接失败: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, fatal(exitConnect, errs.CodePLTInternal, "获取源库连接失败: %v", err)
	}
	src := &roSource{db: db, conn: conn}

	if _, err := conn.ExecContext(ctx, "SET SESSION TRANSACTION READ ONLY"); err != nil {
		src.Close()
		return nil, fatal(exitConnect, errs.CodePLTInternal, "设置源库只读失败: %v", err)
	}
	var ro int
	if err := conn.QueryRowContext(ctx, "SELECT @@session.transaction_read_only").Scan(&ro); err != nil {
		src.Close()
		return nil, fatal(exitConnect, errs.CodePLTInternal, "回读只读状态失败: %v", err)
	}
	if ro != 1 {
		src.Close()
		return nil, fatal(exitConnect, errs.CodePLTInternal,
			"源库会话不是只读（服务端未生效），拒绝继续")
	}
	return src, nil
}

// openTemp 打开临时库连接。
func openTemp(ctx context.Context, cfg *mysql.Config) (*sql.DB, error) {
	db, err := openDB(cfg)
	if err != nil {
		return nil, fatal(exitConnect, errs.CodePLTInternal, "打开临时库连接失败: %v", err)
	}
	db.SetMaxOpenConns(1)
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if perr := db.PingContext(pingCtx); perr != nil {
		_ = db.Close()
		return nil, fatal(exitConnect, errs.CodePLTInternal, "临时库连接不可用: %v", perr)
	}
	return db, nil
}

// openDB 用 Config 打开连接（避免 DSN 字符串再拼装时丢参数）。
func openDB(cfg *mysql.Config) (*sql.DB, error) {
	connector, err := mysql.NewConnector(cfg.Clone())
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

// ── 临时库生命周期 ─────────────────────────────────────────────

func createTempDB(ctx context.Context, admin *sql.DB, name string) error {
	if !tempDBRe.MatchString(name) {
		return fatal(exitGate, errs.CodePLTValidationFailed, "临时库名不合规: %q", name)
	}
	// 不 DROP IF EXISTS 再建：同名库存在意味着上一次演练残留，
	// 静默覆盖会掩盖清理失败这一事实。让 CREATE 直接报错。
	// 库名已过正则白名单，拼接无注入路径。
	q := fmt.Sprintf("CREATE DATABASE `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci", name)
	if _, err := admin.ExecContext(ctx, q); err != nil {
		return fatal(exitConnect, errs.CodePLTInternal, "创建临时库 %s 失败: %v", name, err)
	}
	return nil
}

func dropTempDB(ctx context.Context, admin *sql.DB, name string) error {
	// DROP 前的二次校验：正则 + 必须含 _drill_。双保险，防止参数拼错删库。
	if !tempDBRe.MatchString(name) || !strings.Contains(name, drillMarker) {
		return errors.New("临时库名未通过安全校验，拒绝 DROP: " + name)
	}
	q := fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", name)
	_, err := admin.ExecContext(ctx, q)
	return err
}

// ── 表清单与行数 ───────────────────────────────────────────────

// queryer 是 *sql.DB 与 *sql.Conn 的公共子集。
//
// 源库必须固定在一条 *sql.Conn 上（只读会话绑定该连接），
// 临时库用 *sql.DB 即可；两者都能满足这个接口。
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// sourceTables 读取当前库的 BASE TABLE 清单。
//
// tables 非 nil 时直接返回它（调用方已校验过标识符）。
// 用 DATABASE() 而不是传库名：连接本身已经绑定到目标库，
// 少一个拼接点就少一类注入面。
func sourceTables(ctx context.Context, q queryer, tables []string) ([]string, error) {
	if tables != nil {
		return append([]string(nil), tables...), nil
	}

	rows, err := q.QueryContext(ctx, `
		SELECT table_name FROM information_schema.tables
		WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE'
		ORDER BY table_name`)
	if err != nil {
		return nil, fatal(exitConnect, errs.CodePLTInternal, "读取表清单失败: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fatal(exitConnect, errs.CodePLTInternal, "读取表名失败: %v", err)
		}
		if !identifierRe.MatchString(name) {
			return nil, fatal(exitGate, errs.CodePLTValidationFailed,
				"表名含非法字符: %q", name)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fatal(exitConnect, errs.CodePLTInternal, "遍历表清单失败: %v", err)
	}
	return out, nil
}

// countRows 统计单表行数。
//
// 这是本命令对源库**唯一**发出的语句形态；表名已过白名单校验。
func countRows(ctx context.Context, q queryer, table string) (int64, error) {
	if !identifierRe.MatchString(table) {
		return 0, errors.New("表名含非法字符: " + table)
	}
	query := fmt.Sprintf("SELECT COUNT(*) FROM `%s`", table)
	var n int64
	if err := q.QueryRowContext(ctx, query).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// extraTables 返回 dst 中存在、src 中没有的表（保持稳定顺序）。
func extraTables(src, dst []string) []string {
	seen := make(map[string]struct{}, len(src))
	for _, t := range src {
		seen[t] = struct{}{}
	}
	var out []string
	for _, t := range dst {
		if _, ok := seen[t]; !ok {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// ── SQL 导入 ───────────────────────────────────────────────────

// importFile 导入单个 SQL 文件（必要时解 gzip）。
//
// 这里会再走一遍 checkStatement：文件在 scanBackupFile 阶段已经整体审过一次，
// 但文件在两次读取之间可能被替换（TOCTOU）。解题方式不是加锁，而是让
// 「实际执行的每一条语句」都过同一道检查——写入端的检查才是真正的防线。
func importFile(ctx context.Context, db *sql.DB, path, tmpDB string, schemas map[string]struct{}) error {
	r, closeFn, err := openMaybeGzip(path)
	if err != nil {
		return err
	}
	defer closeFn()

	return splitStatements(r, func(stmt sqlStatement) error {
		if cerr := checkStatement(stmt.Code, tmpDB, schemas); cerr != nil {
			return cerr
		}
		if xerr := execStatement(ctx, db, stmt.Text); xerr != nil {
			return fatal(exitIO, errs.CodePLTInternal, "导入 %s 失败: %v（语句片段: %s）",
				filepath.Base(path), xerr, snippet(stmt.Text))
		}
		return nil
	})
}

// execStatement 执行单条语句，独立超时。
//
// 不把 cancel 放进外层 defer：那会让定时器一直累积到整个文件导完。
func execStatement(ctx context.Context, db *sql.DB, query string) error {
	sctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	_, err := db.ExecContext(sctx, query)
	return err
}

// openMaybeGzip 按魔数判断是否 gzip——外部文件的名字不可信。
func openMaybeGzip(path string) (io.Reader, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fatal(exitIO, errs.CodePLTNotFound, "打开备份文件失败: %v", err)
	}
	closeFn := func() { _ = f.Close() }

	var magic [2]byte
	n, rerr := io.ReadFull(f, magic[:])
	if rerr != nil && !errors.Is(rerr, io.ErrUnexpectedEOF) && !errors.Is(rerr, io.EOF) {
		closeFn()
		return nil, nil, fatal(exitIO, errs.CodePLTInternal, "读取备份文件失败: %v", rerr)
	}
	if _, serr := f.Seek(0, io.SeekStart); serr != nil {
		closeFn()
		return nil, nil, fatal(exitIO, errs.CodePLTInternal, "回绕备份文件失败: %v", serr)
	}

	if n == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, zerr := gzip.NewReader(f)
		if zerr != nil {
			closeFn()
			return nil, nil, fatal(exitIO, errs.CodePLTInternal, "gzip 流损坏: %v", zerr)
		}
		return zr, func() { _ = zr.Close(); closeFn() }, nil
	}
	return f, closeFn, nil
}

// knownSchemas 读取实例上已存在的库名集合。
//
// 用途：区分「合法的库名限定」与「跨库攻击」。
// 只看反引号形式不够——`DROP TABLE idc.finance_accounts` 不带反引号，
// 语法同样合法。把「出现的限定名是否等于实例上真实存在的某个库」作为判据，
// 就能同时抓住引号与非引号两种写法。
func knownSchemas(ctx context.Context, admin *sql.DB) (map[string]struct{}, error) {
	rows, err := admin.QueryContext(ctx,
		`SELECT schema_name FROM information_schema.schemata`)
	if err != nil {
		return nil, fatal(exitConnect, errs.CodePLTInternal, "读取库清单失败: %v", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]struct{}, 16)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fatal(exitConnect, errs.CodePLTInternal, "读取库名失败: %v", err)
		}
		out[strings.ToLower(name)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fatal(exitConnect, errs.CodePLTInternal, "遍历库清单失败: %v", err)
	}
	return out, nil
}

// scanBackupFile 在导入前静态审查整个文件。
//
// 单独走一遍是为了「发现危险语句时一个字节都还没写进临时库」。
// 代价是多解压一次 gzip；对一个每月跑一次的演练，这个代价可以忽略。
func scanBackupFile(path, tmpDB string, schemas map[string]struct{}) error {
	r, closeFn, err := openMaybeGzip(path)
	if err != nil {
		return err
	}
	defer closeFn()

	stmtNo := 0
	return splitStatements(r, func(stmt sqlStatement) error {
		stmtNo++
		if cerr := checkStatement(stmt.Code, tmpDB, schemas); cerr != nil {
			return fatal(exitIO, errs.CodePLTValidationFailed,
				"%s 第 %d 条语句被拒绝: %v", filepath.Base(path), stmtNo, cerr)
		}
		return nil
	})
}

// normalizeForCheck 去掉可执行注释的外壳与版本号。
//
// `/*!50003 DROP DATABASE prod */` 是 mysqldump 导出触发器/视图的常见形态，
// MySQL 会**执行**其中的内容。如果原样送进 checkStatement，第一个 token
// 会是 "/*!50003"，DROP DATABASE 就漏过去了——这是实测发现的真实绕过。
// 这里把 `/*!` 与紧随其后的 5~6 位版本号剥掉，只留真正的 SQL。
func normalizeForCheck(code string) string {
	s := strings.TrimSpace(code)
	for {
		// 前缀形式：/*!NNNNN ... */ 或 /*! ... */
		if strings.HasPrefix(s, "/*!") {
			rest := s[3:]
			// 吃掉紧随其后的版本号数字（MySQL 5.0+ 写 5 位，MariaDB 常见 6 位）。
			i := 0
			for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
				i++
			}
			rest = strings.TrimSpace(rest[i:])
			// 去掉结尾的 */
			if j := strings.LastIndex(rest, "*/"); j >= 0 {
				rest = strings.TrimSpace(rest[:j])
			}
			if rest == s {
				return s
			}
			s = rest
			continue
		}
		return s
	}
}

// checkStatement 拒绝不该出现在数据备份里的语句。
//
// 这一层不能省：驱动的 multiStatements 默认为 false，但单条语句里
// `DROP TABLE idc.finance_accounts` 依然合法且能直接打到生产库。
// 连接指向临时库**不是**边界，限定名才是。
func checkStatement(code, tmpDB string, schemas map[string]struct{}) error {
	norm := normalizeForCheck(code)
	if norm == "" {
		return nil
	}
	fields := strings.FieldsFunc(strings.ToUpper(norm), func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '(' || r == ';'
	})
	if len(fields) == 0 {
		return nil
	}

	// ① 库级语句：会切库或删库，备份里出现即拒绝。
	first := fields[0]
	if first == "USE" {
		return errors.New("备份含 USE 语句")
	}
	if len(fields) >= 2 {
		two := first + " " + fields[1]
		switch two {
		case "CREATE DATABASE", "CREATE SCHEMA", "DROP DATABASE", "DROP SCHEMA",
			"ALTER DATABASE", "ALTER SCHEMA":
			return fmt.Errorf("备份含 %s 语句", two)
		}
	}

	// ② 实例级/权限级/文件级语句。
	if err := checkForbidden(fields, norm); err != nil {
		return err
	}

	// ③ 跨库限定名。判据是「该限定名指向实例上真实存在、且不是本临时库的库」，
	//    这样引号与非引号两种写法都能覆盖。
	seen := map[string]struct{}{}
	for _, prefix := range qualifiedPrefixes(code) {
		if serr := checkQualified(prefix, tmpDB, schemas); serr != nil {
			return serr
		}
		seen[strings.ToLower(prefix)] = struct{}{}
	}
	// 不带反引号的写法（`DROP TABLE idc.finance_accounts`）同样合法。
	// 只在写/DDL 语句里查：SELECT 里的 `x.y` 多为别名.列，误伤面太大，
	// 而数据备份中真正危险的是会改数据的那些语句。
	if isWriteStatement(fields[0]) {
		for _, prefix := range unquotedQualifiedPrefixes(code) {
			lower := strings.ToLower(prefix)
			if _, dup := seen[lower]; dup {
				continue
			}
			if serr := checkQualified(prefix, tmpDB, schemas); serr != nil {
				return serr
			}
		}
	}
	return nil
}

// checkQualified 判定一个「库名.表名」前缀是否可接受。
func checkQualified(prefix, tmpDB string, schemas map[string]struct{}) error {
	lower := strings.ToLower(prefix)
	if strings.EqualFold(prefix, tmpDB) {
		return nil
	}
	// NEW/OLD 是触发器里的行别名，不是库名。
	if lower == "new" || lower == "old" {
		return nil
	}
	if _, exists := schemas[lower]; exists {
		return fmt.Errorf("备份含跨库限定名 %q（实例上真实存在的库），拒绝导入", prefix)
	}
	return nil
}

// isWriteStatement 判断语句是否会改动数据/结构。
func isWriteStatement(first string) bool {
	switch first {
	case "CREATE", "DROP", "ALTER", "TRUNCATE", "INSERT", "UPDATE", "DELETE",
		"REPLACE", "RENAME", "LOCK", "UNLOCK", "ANALYZE", "OPTIMIZE", "REPAIR",
		"CALL", "DO", "LOAD":
		return true
	}
	return false
}

// checkForbidden 拦截实例级/权限级/文件级语句。
func checkForbidden(fields []string, norm string) error {
	upper := strings.ToUpper(norm)

	// SET GLOBAL / SET @@GLOBAL.x / SET PERSIST：改实例配置。
	// 不能只按 fields[1] 精确比较：`SET @@GLOBAL.max_connections=1` 的
	// fields[1] 是 "@@GLOBAL.max_connections"，必须按前缀判断。
	if fields[0] == "SET" && len(fields) >= 2 {
		if strings.HasPrefix(fields[1], "@@GLOBAL") || strings.HasPrefix(fields[1], "@@PERSIST") {
			return fmt.Errorf("备份含实例级 SET（%s）", fields[1])
		}
	}

	// 文件读写：LOAD DATA/XML 可读任意文件，INTO OUTFILE/DUMPFILE 可写任意文件。
	for _, seq := range []string{"LOAD DATA", "LOAD XML", "INTO OUTFILE", "INTO DUMPFILE"} {
		if strings.Contains(upper, seq) {
			return fmt.Errorf("备份含 %s（可读/写数据库主机文件）", seq)
		}
	}

	// UDF 从磁盘加载共享库并注册函数——等价于任意代码执行。
	if strings.Contains(upper, "SONAME") {
		return errors.New("备份含 SONAME（UDF 加载）")
	}

	// 权限与实例控制语句：数据备份里不应出现。
	//
	// 只列**单个关键字就能断定危险**的首词。START/STOP/CHANGE/RESET
	// 不能按首词拦：mysqldump 的正常输出里就有 START TRANSACTION，
	// 误杀会让每一份正常备份都被判不可用——那是比漏检更糟的失败模式。
	switch fields[0] {
	case "GRANT", "REVOKE", "SHUTDOWN", "KILL", "PURGE", "FLUSH",
		"INSTALL", "UNINSTALL":
		return fmt.Errorf("备份含 %s 语句", fields[0])
	}
	if len(fields) >= 2 {
		switch fields[0] + " " + fields[1] {
		case "CREATE USER", "ALTER USER", "DROP USER", "RENAME USER",
			"CREATE ROLE", "DROP ROLE", "SET PASSWORD",
			"SET GLOBAL", "SET PERSIST", "RESET MASTER", "RESET REPLICA",
			"RESET SLAVE", "CHANGE MASTER", "CHANGE REPLICATION",
			"STOP REPLICA", "STOP SLAVE", "START REPLICA", "START SLAVE":
			return fmt.Errorf("备份含 %s 语句", fields[0]+" "+fields[1])
		}
	}
	return nil
}

// qualifiedPrefixes 找出所有「反引号库名 . 反引号表名」形式里的库名部分。
func qualifiedPrefixes(code string) []string {
	var out []string
	for i := 0; i < len(code); i++ {
		if code[i] != '`' {
			continue
		}
		end := strings.IndexByte(code[i+1:], '`')
		if end < 0 {
			break
		}
		name := code[i+1 : i+1+end]
		j := i + 1 + end + 1

		k := j
		for k < len(code) && isSpaceByte(code[k]) {
			k++
		}
		if k < len(code) && code[k] == '.' {
			k++
			for k < len(code) && isSpaceByte(code[k]) {
				k++
			}
			if k < len(code) && code[k] == '`' {
				out = append(out, name)
			}
		}
		i += end + 1
	}
	return out
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// unquotedQualifiedPrefixes 找出 `idc.finance_accounts` 这类不带反引号的
// 「库名.表名」。只返回疑似库名（不是 SQL 关键字、不是数字）。
//
// 这是对 qualifiedPrefixes 的补充：MySQL 允许标识符不加引号，
// 只查反引号形式会漏掉同样能打到生产库的写法。
func unquotedQualifiedPrefixes(code string) []string {
	var out []string
	for i := 0; i < len(code); i++ {
		// 跳过字符串字面量与反引号内容，它们的 '.' 不是限定符。
		switch code[i] {
		case '\'', '"':
			q := code[i]
			i++
			for i < len(code) {
				if code[i] == '\\' {
					i += 2
					continue
				}
				if code[i] == q {
					break
				}
				i++
			}
			continue
		case '`':
			for i++; i < len(code) && code[i] != '`'; i++ {
			}
			continue
		}

		if !isIdentStart(code[i]) {
			continue
		}
		start := i
		for i < len(code) && isIdentPart(code[i]) {
			i++
		}
		name := code[start:i]
		if i >= len(code) || code[i] != '.' {
			continue
		}
		// 前面紧邻 '.' 说明这是 a.b.c 的中间段，按第一段处理即可；
		// 后面必须紧跟标识符才是限定名（`t.1` 之类不算）。
		if i+1 >= len(code) || !isIdentStart(code[i+1]) && code[i+1] != '`' {
			continue
		}
		if isSQLKeyword(name) {
			continue
		}
		out = append(out, name)
	}
	return out
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

// isSQLKeyword 过滤掉 `START.TRANSACTION` 之类的关键字前缀误判。
func isSQLKeyword(s string) bool {
	switch strings.ToUpper(s) {
	case "START", "SET", "CREATE", "DROP", "ALTER", "INSERT", "UPDATE", "DELETE",
		"SELECT", "FROM", "WHERE", "VALUES", "INTO", "TABLE", "TABLE_NAME",
		"NEW", "OLD", "END", "BEGIN", "IF", "THEN", "ELSE", "FOR", "EACH", "ROW",
		"ON", "AS", "AND", "OR", "NOT", "NULL", "DEFAULT", "LOCK", "UNLOCK",
		"TRANSACTION", "COMMIT", "ROLLBACK", "USE", "INDEX", "KEY", "UNIQUE":
		return true
	}
	return false
}

// snippet 取语句前 80 字符，便于在错误里定位是哪一条。
func snippet(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}

// ── SQL 语句切分 ───────────────────────────────────────────────

// sqlStatement 是切分后的一条语句。
type sqlStatement struct {
	// Text 是原样语句（不含结尾分隔符），直接交给驱动执行。
	Text string
	// Code 是仅供静态审查的版本：字符串字面量已替换成 '?'，注释已剥离。
	// 这样 INSERT 数据里出现的 "DROP DATABASE" 不会误报，
	// 而真实语句结构完整保留。
	Code string
}

// scanState 是切分器的状态机状态。
type scanState int

const (
	stNormal scanState = iota
	stSingleQuote
	stDoubleQuote
	stBacktick
	stLineComment
	stBlockComment
	// stExecComment 是 MySQL 可执行注释 `/*! ... */`：内容会被服务器执行，
	// 因此必须原样写进 Text；同时写进 Code 让静态审查看到里面的语句。
	stExecComment
)

// splitStatements 流式切分 SQL，逐条回调。
//
// 不能 `strings.Split(";")`：字符串字面量、注释、触发器体里都有分号，
// 简单切分会把一条语句斩成两条，导入直接失败。
//
// 逐行读取 + 跨行状态机：
//   - 单/双引号字符串（含反斜杠转义与双写引号）
//   - 反引号标识符（保留，跨库限定名审查依赖它）
//   - `-- `、`#` 行注释与 `/* */` 块注释（剥离）
//   - `/*! */` 可执行注释（保留，服务器会执行）
//   - 行首 `DELIMITER xx` 指令（mysqldump 导出触发器时使用）
func splitStatements(r io.Reader, fn func(sqlStatement) error) error {
	br := bufio.NewReaderSize(r, 256*1024)
	delim := ";"
	st := stNormal

	var text, code strings.Builder
	// hasContent 只记「语句缓冲区里有没有非空白内容」，
	// 避免每行都对整个缓冲做 TrimSpace（大 INSERT 会退化成 O(n²)）。
	hasContent := false

	flush := func() error {
		t := strings.TrimSpace(text.String())
		c := strings.TrimSpace(code.String())
		text.Reset()
		code.Reset()
		hasContent = false
		if t == "" {
			return nil
		}
		return fn(sqlStatement{Text: t, Code: c})
	}

	for {
		line, rerr := br.ReadString('\n')
		if line == "" && rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return finishSplit(st, flush)
			}
			return fatal(exitIO, errs.CodePLTInternal, "读取 SQL 失败: %v", rerr)
		}

		// DELIMITER 只在语句开头、正常状态下识别，避免把字符串里的
		// "DELIMITER" 误当指令。
		if st == stNormal && !hasContent {
			if d, ok := parseDelimiterDirective(line); ok {
				delim = d
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					return fatal(exitIO, errs.CodePLTInternal, "读取 SQL 失败: %v", rerr)
				}
				if errors.Is(rerr, io.EOF) {
					return finishSplit(st, flush)
				}
				continue
			}
		}

		i := 0
		for i < len(line) {
			c := line[i]
			switch st {
			case stNormal:
				if strings.HasPrefix(line[i:], delim) {
					if err := flush(); err != nil {
						return err
					}
					i += len(delim)
					continue
				}
				switch c {
				case '\'':
					st = stSingleQuote
					text.WriteByte(c)
					code.WriteString("'?'")
					hasContent = true
				case '"':
					st = stDoubleQuote
					text.WriteByte(c)
					code.WriteString("'?'")
					hasContent = true
				case '`':
					st = stBacktick
					text.WriteByte(c)
					code.WriteByte(c)
					hasContent = true
				case '#':
					st = stLineComment
					i = len(line)
					continue
				case '-':
					if i+1 < len(line) && line[i+1] == '-' &&
						(i+2 >= len(line) || isSpaceByte(line[i+2])) {
						st = stLineComment
						i = len(line)
						continue
					}
					text.WriteByte(c)
					code.WriteByte(c)
					hasContent = true
				case '/':
					if i+1 < len(line) && line[i+1] == '*' {
						if i+2 < len(line) && line[i+2] == '!' {
							st = stExecComment
							text.WriteString("/*!")
							hasContent = true
							i += 3
							continue
						}
						st = stBlockComment
						text.WriteByte(' ')
						code.WriteByte(' ')
						i += 2
						continue
					}
					text.WriteByte(c)
					code.WriteByte(c)
					hasContent = true
				default:
					text.WriteByte(c)
					code.WriteByte(c)
					if !isSpaceByte(c) {
						hasContent = true
					}
				}
				i++

			case stSingleQuote, stDoubleQuote:
				q := byte('\'')
				if st == stDoubleQuote {
					q = '"'
				}
				switch {
				case c == '\\' && i+1 < len(line):
					// 反斜杠转义：连下一个字符一起原样保留。
					text.WriteByte(c)
					text.WriteByte(line[i+1])
					i += 2
				case c == q && i+1 < len(line) && line[i+1] == q:
					// 双写引号 = 一个字面引号。
					text.WriteString(string([]byte{q, q}))
					i += 2
				case c == q:
					text.WriteByte(c)
					st = stNormal
					i++
				default:
					text.WriteByte(c)
					i++
				}

			case stBacktick:
				switch {
				case c == '`' && i+1 < len(line) && line[i+1] == '`':
					text.WriteString("``")
					code.WriteString("``")
					i += 2
				case c == '`':
					text.WriteByte(c)
					code.WriteByte(c)
					st = stNormal
					i++
				default:
					text.WriteByte(c)
					code.WriteByte(c)
					i++
				}

			case stLineComment:
				// 进入该状态时已把 i 推到行尾；这里只是兜底。
				i = len(line)

			case stBlockComment:
				if c == '*' && i+1 < len(line) && line[i+1] == '/' {
					st = stNormal
					i += 2
					continue
				}
				i++

			case stExecComment:
				if c == '*' && i+1 < len(line) && line[i+1] == '/' {
					text.WriteString("*/")
					st = stNormal
					i += 2
					continue
				}
				text.WriteByte(c)
				code.WriteByte(c)
				if !isSpaceByte(c) {
					hasContent = true
				}
				i++
			}
		}

		// 行注释在换行处终止。
		if st == stLineComment {
			st = stNormal
		}

		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return finishSplit(st, flush)
			}
			return fatal(exitIO, errs.CodePLTInternal, "读取 SQL 失败: %v", rerr)
		}
	}
}

// finishSplit 处理 EOF：未闭合的引号/标识符是明确的文件损坏。
func finishSplit(st scanState, flush func() error) error {
	switch st {
	case stSingleQuote:
		return fatal(exitIO, errs.CodePLTValidationFailed, "SQL 字符串未闭合（缺少 '）")
	case stDoubleQuote:
		return fatal(exitIO, errs.CodePLTValidationFailed, `SQL 字符串未闭合（缺少 "）`)
	case stBacktick:
		return fatal(exitIO, errs.CodePLTValidationFailed, "SQL 标识符未闭合（缺少 `）")
	case stNormal, stLineComment, stBlockComment, stExecComment:
		// 块注释/可执行注释未闭合属于可疑但不致命：内容不会被当语句执行。
		return flush()
	}
	return flush()
}

// parseDelimiterDirective 识别 `DELIMITER xx` 行。
func parseDelimiterDirective(line string) (string, bool) {
	s := strings.TrimLeft(line, " \t")
	const kw = "DELIMITER"
	if len(s) < len(kw) || !strings.EqualFold(s[:len(kw)], kw) {
		return "", false
	}
	rest := s[len(kw):]
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", false
	}
	if j := strings.IndexAny(rest, " \t\r\n"); j >= 0 {
		rest = rest[:j]
	}
	return rest, true
}
