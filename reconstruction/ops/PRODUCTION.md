# 生产部署：Go 二进制 + systemd + Nginx（无 Docker）

> 用户 2026-11-16 确认的架构。本文覆盖「不走容器直接跑二进制」需要额外处理的所有运维面。

## 0. 架构总览

```
Internet
   │  HTTPS (443)
   ▼
┌─────────────────────────────────────────┐
│ Nginx（TLS 终止 / 静态资源 / 第一道限流）   │
└──────────────┬──────────────────────────┘
               │ 127.0.0.1:8080 (HTTP, 回环)
               ▼
┌─────────────────────────────────────────┐
│ Go 二进制 × 4（systemd 守护）              │
│   api / worker / scheduler / vnc-relay   │
└──────────────┬──────────────────────────┘
               │
      ┌────────┴────────┐
      ▼                 ▼
   MySQL 8            Redis 7
```

**为什么这么分**：
- Nginx 负责 TLS、静态文件、连接层限流（应用层 `platform/ratelimit` 是第二道）
- Go 只管业务；**静态资源不经 Go**，省一次进程间拷贝
- 四个 Go 进程各司其职，任何一个崩溃不影响其它三个（但都必须配守护）

---

## 1. 配置文件与环境变量管理

**原则：配置只从环境变量读，不落代码、不落镜像。**

| 项 | 做法 |
| --- | --- |
| 配置来源 | `/etc/caiwu/{api,worker,scheduler,vnc-relay}.env`，权限 `0600`，属主 `caiwu` |
| 加载方式 | systemd `EnvironmentFile=`，不走 Docker/容器编排 |
| 敏感值 | `JWT_SECRET`（≥32 字节）、`DB_PASSWORD`、`REDIS_PASSWORD`、支付密钥 —— **只进 env 文件** |
| 启动校验 | `config.Load()` 缺任一项即**失败退出**（不降级启动）；`config.String()` 对密钥脱敏 |
| 环境分层 | `APP_ENV` = `local` / `staging` / `prod`；**同一二进制**跨环境复用，差异只在 env 文件 |

**为什么不用配置文件（YAML/TOML）**：
配置文件容易被误提交进 git（本项目已有前车之鉴：历史上曾把 45MB 生产库 dump 提交进仓库）。
环境变量 + `EnvironmentFile` 的权限模型更清晰。

**密钥轮换流程**（无 Docker 时是手工操作，必须写清）：

```bash
# JWT 轮换（会强制所有用户重新登录）
NEW=$(openssl rand -base64 48)
sudo sed -i.bak "s|^JWT_SECRET=.*|JWT_SECRET=$NEW|" /etc/caiwu/api.env
sudo systemctl restart caiwu-api        # 单实例：重启即生效
# 多实例：先滚动重启，旧 token 在 accessTTL 内仍有效（约 15min）

# 数据库口令轮换
# 1) 先在 MySQL 侧改：ALTER USER 'caiwu'@'127.0.0.1' IDENTIFIED BY '<new>';
# 2) 再改 env 文件并 restart（顺序不能反，否则连接中断）
```

---

## 2. 日志、监控、进程守护

### 2.1 日志

| 层 | 做法 |
| --- | --- |
| Go 应用 | `log/slog` 结构化 JSON → **stdout**（不写文件） |
| systemd | `StandardOutput=journal` → journald |
| 保留 | `/etc/systemd/journald.conf` 设 `SystemMaxUse=2G`、`MaxRetentionSec=30day` |
| 查询 | `journalctl -u caiwu-api -f`、`journalctl -u caiwu-api --since "1 hour ago" \| jq` |
| PII | 应用层已脱敏（`platform/audit` 的 `Redact`）；**禁止在日志里打原始 token/密钥** |

**为什么不写文件 + logrotate**：journald 自带轮转与索引，少一套配置、少一个失败点。

### 2.2 监控

| 指标 | 来源 |
| --- | --- |
| HTTP 请求数 / 耗时 / 并发 | `caiwu_http_requests_total`、`caiwu_http_request_duration_seconds`、`caiwu_http_in_flight_requests` |
| Go 运行时 | `go_goroutines`、`go_gc_*`、`go_memstats_*` |
| 进程 | `process_*` |
| 抓取 | Prometheus → `http://127.0.0.1:8080/metrics`（**Nginx 只放行内网**） |

**必须配的告警**（阈值写进运维手册）：

| 告警 | 条件 |
| --- | --- |
| 5xx 率高 | `rate(caiwu_http_requests_total{status=~"5.."}[5m]) > 0.001` |
| P99 超标 | 读接口 > 100ms、写接口 > 300ms |
| 进程存活 | `up{job="caiwu"} == 0` |
| 队列积压 | Asynq 队列深度 > 阈值（worker 需单独暴露） |
| 备份失败 | 连续 2 次失败 |

### 2.3 进程守护

**四个常驻进程全部用 systemd**（`ops/systemd/*.service`）：

| 进程 | `Restart=` | `TimeoutStopSec` | 备注 |
| --- | --- | --- | --- |
| api | always / 5s | 30s | 优雅关闭对齐 `HTTP_SHUTDOWN_TIMEOUT` |
| worker | always / 5s | **120s** | 在途任务可能较长，避免腰斩后重复执行 |
| scheduler | always / 5s | 60s | 不能改成外部 cron 分钟级拉起（丢 next-run 与互斥状态） |
| vnc-relay | always / 5s | 30s | 长连接；`LimitNOFILE=131072` |

**验证自愈**（必须真跑，不能只看 unit 存在）：

```bash
sudo systemctl kill -s SIGKILL caiwu-api && sleep 8 && systemctl is-active caiwu-api
systemctl is-enabled caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay
```

---

## 3. 优雅退出

Go 侧已实现（`cmd/api/main.go`）：

```go
stop := make(chan os.Signal, 1)
signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
// ...
ctx, cancel := context.WithTimeout(context.Background(), cfg.HTTP.ShutdownTimeout)
srv.Shutdown(ctx)   // 停止接受新连接，等待在途请求完成
```

**配合项**（数值以 `internal/platform/config/config.go` 的默认值为准，2026-11-19 核对）：

| 项 | 默认值 | 说明 |
| --- | --- | --- |
| `HTTP_SHUTDOWN_TIMEOUT` | **20s** | 必须 **< systemd `TimeoutStopSec`**（`caiwu-api.service` 是 30s），否则 systemd 会 SIGKILL 兜底 |
| `HTTP_READ_TIMEOUT` | 15s | 读请求（含 header）超时 |
| `HTTP_WRITE_TIMEOUT` | **30s** | 写响应超时 |
| `HTTP_IDLE_TIMEOUT` | 60s | keep-alive 空闲连接存活 |
| Nginx `proxy_read_timeout` | 30s | 与 Go 的 `WriteTimeout` **同值** |

> **旧版本此处有两个错值，已更正**：曾写 `HTTP_SHUTDOWN_TIMEOUT` 默认 15s
> （实际 20s）、Nginx 注释写「Go 的 WriteTimeout 默认 15s」（实际 30s）。
> 来源：审计 `OPS-DOC-DRIFT`。
>
> **超时链的边界**：Nginx `proxy_read_timeout` 与 Go `HTTP_WRITE_TIMEOUT`
> **同为 30s**，属「同时到点」——长请求可能被**两侧同时**判定超时，Nginx 记
> 504 而 Go 记写失败。若要把判定权只留给一侧，应把 Nginx 调到 > 30s（例如 35s）。

**单实例重启的 502 窗口**：`systemctl restart` 会先停后起，期间 Nginx 返回 502。
若要消除，需：
- 双实例 + `upstream` 两个 server（`max_fails=1 fail_timeout=10s`），或
- 用 `systemctl reload-or-restart` + 二进制热切换（本项目未实现）。

**当前状态如实说明**：P2 阶段是**单实例**，重启有秒级 502。多实例方案留待 P7 切流设计。

---

## 4. 数据库迁移

**无 Docker 时迁移由独立二进制 `etl` 或 `migrate` 工具执行**，不走"启动时自动迁移"。

| 项 | 做法 |
| --- | --- |
| 工具 | `golang-migrate`（`migrate` 命令）或 `./caiwu-etl migrate` |
| 时机 | **部署前**单独执行，不放在 `ExecStartPre`（迁移失败会让 systemd 反复重启） |
| 顺序 | 先迁移 → 再重启 api |
| 回滚 | `migrate down 1`；**财务表禁止 down**（红线） |
| 幂等 | 每个迁移脚本必须可重复执行（`IF NOT EXISTS` / 版本表） |
| 记录 | 每次迁移写 `RUNLOG.md`（版本号、耗时、结果） |

```bash
# 部署流程（写进 runbook）
cd /app
./etl migrate status                     # 只读
./etl migrate up --dry-run               # 先看会做什么
./etl migrate up                         # 真执行；dirty 版本会拒绝继续
sudo systemctl restart caiwu-api caiwu-worker caiwu-scheduler
```

> 迁移目录默认 `<etl 所在目录>/db/migrations`（即 `/app/bin/db/migrations`），
> `deploy.sh` 会随二进制一起 rsync 过去；手工执行时用 `--dir` 显式指定。
> **不要**在服务器上依赖 `go install .../cmd/migrate`：那需要 `-tags mysql`
> 才有驱动，且服务器上没有 Go 工具链。

**为什么不做"启动自动迁移"**：
多个实例同时启动会并发迁移；迁移失败时 systemd `Restart=always` 会陷入重启循环。
迁移必须是**显式、可观测、可回滚**的独立步骤。

---

## 5. 时区与 CA 证书

**无容器时这两样都不是自动就有的**（精简 Linux 可能缺 tzdata、缺 `/etc/ssl/certs`）。

已实现 `platform/runtime/hostenv.go`，在**启动期**检查三项：

| 检查 | 失败后果 | 处理 |
| --- | --- | --- |
| 时区数据库 | `time.LoadLocation("Asia/Shanghai")` 失败 | **已嵌入 `time/tzdata`**，不依赖宿主机 |
| CA 根证书 | 出站 HTTPS（支付宝/微信/上游）握手失败 | 装 `ca-certificates` |
| 临时目录 | 备份/归档写临时文件失败 | 设 `TMPDIR` 到可写目录 |

**已做**：四个 `cmd/` 入口里 **api / worker / scheduler / etl** 都加了
`import _ "time/tzdata"`，把时区数据库编进二进制（实测 +430KB）。
**因此宿主机缺 tzdata 也不影响**这几个进程——这一整类故障已消除。

> **`vnc-relay` 没有 import `time/tzdata`（2026-11-19 核实，审计 `OPS-DOC-DRIFT`）**。
> 它目前是空壳（`OPS-WORKER-STUB`），不做时间格式化，所以现在没有实际影响；
> **但一旦它开始渲染时间戳，宿主机缺 tzdata 就会在运行期以 UTC 显示**。
> 补齐方式：在 `cmd/vnc-relay/main.go` 加同一个 blank import。本文件上一版写
> 「四个入口都加了」，与实测不符，已更正。

> 仍保留启动期检查（`hostenv.checkTimezone`）：它顺带验证二进制本身没被裁坏，
> 且给出明确的失败信息，而不是让 `LoadLocation` 在业务代码里悄悄返回 UTC。
>
> **检查只在 `cmd/api` 调用（`main.go` 的 `hostenv.CheckAll()`）**：worker /
> scheduler / etl / vnc-relay 都不调用。本文件上一版说「`hostenv.CheckAll()` 缺
> tzdata/CA 即退出」，对其它三个进程不成立。

**服务器必须的软件包**：

```bash
# Debian/Ubuntu
apt-get install -y ca-certificates tzdata
# CentOS/RHEL
yum install -y ca-certificates tzdata
```

---

## 6. CGO：二进制必须静态链接

**这是无 Docker 部署最容易踩的坑**：本机 `CGO_ENABLED` 默认是 `1`，
直接 `go build` 出来的 Linux 二进制会动态链接 glibc；部署到另一台机器时若 glibc 版本不同，
会报 `version 'GLIBC_2.xx' not found`。

**本项目做法**（`Makefile`）：

```bash
make build-prod      # CGO_ENABLED=0 GOOS=linux -trimpath -ldflags "-s -w"
make build-verify-static   # 断言产物无动态依赖
```

`build-prod` 会**自动断言**每个产物 `file` 输出含 `statically linked`，否则失败。

**实测**（2026-11-16）：

```
bin/linux-amd64/api: ELF 64-bit LSB executable, x86-64, statically linked, stripped
```

**唯一代价**：`CGO_ENABLED=0` 时 DNS 解析走 Go 自带的纯 Go 解析器，
不使用系统 `nsswitch.conf`（如 `hosts: files dns` 的特殊配置、mDNS）。
本项目只连 MySQL/Redis/HTTP 网关（都是 A 记录或内网 IP），**不受影响**。
若将来需要 NSS 特性（LDAP 认证、自定义 resolver），需改回 CGO 并接受动态链接。

---

## 7. 多环境一致性（靠脚本/CI，不靠人）

**无 Docker 时，环境差异是最容易失控的地方。** 本项目的保证手段：

| 手段 | 做什么 |
| --- | --- |
| **同一二进制** | `build-prod` 的产物在 local/staging/prod **完全一致**，差异只在 env 文件 |
| **生成物入库** | `make generate-check` 在 CI 断言「重新生成无 diff」 |
| **启动期校验** | `config.Load()` 缺项即退出（所有进程）；`hostenv.CheckAll()` 仅在 **api** 进程调用——缺 tzdata 致命、缺 CA/临时目录按告警（`CheckResult.Fatal` 区分） |
| **CI 全绿才合并** | build / vet / lint / test / govulncheck / generate-check |
| **部署脚本** | 见 §8；**禁止手工 scp + 手工 restart** |
| **版本可见** | `/version` 返回 `version`/`commit`/`build_time`（`-ldflags` 注入） |

**环境差异清单**（部署前逐条核对）：

| 项 | local | staging | prod |
| --- | --- | --- | --- |
| `APP_ENV` | `local` | `staging` | `prod` |
| `JWT_SECRET` | 测试值 | 独立值 | **32+ 字节随机** |
| `DB_HOST` | 127.0.0.1 | staging 库 | 生产库 |
| `LOG_LEVEL` | `debug` | `info` | `info` |
| `OTEL_*` | 空（禁用） | Collector 地址 | Collector 地址 |
| `HTTP_ADDR` | `127.0.0.1:8080` | `127.0.0.1:8080` | `127.0.0.1:8080` |
| `TRUSTED_PROXIES` | 空 | `127.0.0.1/32,::1/128` | `127.0.0.1/32,::1/128` |

> **OTel 当前只有配置字段，尚未接入 exporter**（`go.mod` 无 otel 依赖，
> `internal/platform/obs` 只有 Prometheus）。上面的 Collector 地址属于计划，
> 在真接入前填与不填都不影响行为——但不要在部署分析里把它当作「已启用」。

---

## 8. 部署流程（Runbook）

```bash
# ── 1. 构建（在 CI 或构建机）──
git checkout <tag>
make build-prod
make build-verify-static
sha256sum bin/linux-amd64/* > bin/linux-amd64/SHA256SUMS

# ── 2. 传输（scp/rsync，不要手工逐个传）──
rsync -av --delete bin/linux-amd64/ deploy@host:/app/bin.new/
scp bin/linux-amd64/SHA256SUMS deploy@host:/app/bin.new/

# ── 3. 服务器上：校验 → 迁移 → 切换 ──
ssh deploy@host
cd /app/bin.new && sha256sum -c SHA256SUMS || exit 1

cd /app
./etl migrate up --dry-run
./etl migrate up
sudo systemctl stop caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay
sudo mv bin bin.old && sudo mv bin.new bin       # 原子切换
sudo systemctl start caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay

# ── 4. 验证 ──
curl -fsS localhost:8080/healthz
curl -fsS localhost:8080/readyz    # 依赖可用才 200
systemctl is-active caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay
curl -fsS localhost:8080/version   # 确认版本是新的

# ── 5. 回滚（若验证失败）──
sudo systemctl stop caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay
sudo mv bin bin.bad && sudo mv bin.old bin
./etl migrate down 1               # 仅当本次有迁移；财务表禁止 down
sudo systemctl start caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay
```

**保留策略**：`bin.old` 保留至下次部署；`bin.bad` 保留 7 天供事后分析。

---

## 8.1 请求体上限的两层配置（不要只改一层）

| 层 | 配置 | 值 | 作用 |
| --- | --- | --- | --- |
| Nginx | `client_max_body_size` | **2m** | 连接层先拒绝超大 body，避免占用 Go 进程内存 |
| Go | `httpx.DecodeJSON(..., maxBytes)` | **1MB**（默认） | 应用层兜底；单接口可传更小值 |

**为什么 Go 更严**：Nginx 是「统一的粗筛」，Go 是「按接口精筛」。
若某接口需要更大 body（如批量导入），应**该接口单独放宽 `maxBytes`**，
并在 Nginx 对应 `location` 提高 `client_max_body_size`——**两层都要改**，
只改一层会出现「Nginx 放行了但 Go 拒绝」或反之。

当前无大 body 接口（上传走独立对象存储），两层都是紧的。

## 9. 首次上线检查清单

| # | 项 | 命令 |
| --- | --- | --- |
| 1 | tzdata + ca-certificates 已装 | `dpkg -l tzdata ca-certificates \| grep ^ii` |
| 2 | 二进制静态 | `file /app/bin/api \| grep "statically linked"` |
| 3 | env 文件权限 0600 | `stat -c '%a %U' /etc/caiwu/api.env` → `600 caiwu` |
| 4 | 四个 unit 已 enable | `systemctl is-enabled caiwu-{api,worker,scheduler,vnc-relay}` |
| 5 | 自愈有效 | `systemctl kill -s SIGKILL caiwu-api && sleep 8 && systemctl is-active caiwu-api` |
| 6 | `/readyz` 真实反映依赖 | 停 MySQL 后应返回 503 |
| 7 | Nginx 配置语法 | `nginx -t` |
| 8 | `/metrics` 仅内网 | `curl -m2 http://<public-ip>/metrics` → 403 |
| 9 | 日志进 journald | `journalctl -u caiwu-api -n 20` |
| 10 | 备份可恢复 | `systemctl start caiwu-backup-drill.service` 后看 exit 码（见 `ROLLBACK.md`） |
| 11 | 备份演练定时器已启用 | `systemctl list-timers caiwu-backup-drill.timer` |
