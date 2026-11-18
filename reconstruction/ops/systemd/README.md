# 常驻进程守护（systemd）

> 覆盖《重构任务文档》第五节「四个常驻进程必须配守护」与第八节门禁第 10 条。
> **本目录只交付 unit 文件与安装说明，实际部署属人工动作（需 root）**。

## 四个常驻进程

| 进程 | unit 文件 | 为什么必须常驻 |
| --- | --- | --- |
| `api` | `caiwu-api.service` | `ListenAndServe` 是持续监听循环；分钟级重启 → Nginx 期间全 502 |
| `worker` | `caiwu-worker.service` | Asynq 持有 Redis 连接池 / prefetch / 并发信号量 / in-flight 租约 / heartbeat |
| `scheduler` | `caiwu-scheduler.service` | `robfig/cron` 依赖进程记住 next-run、槽位序号、`withoutOverlapping` 互斥 |
| `vnc-relay` | `caiwu-vnc-relay.service` | TCP/WebSocket 双向长连接；重启即掐断所有在线 VNC 会话 |

`etl` **不在**此列：它是一次性程序（迁移/归档/对账），按需执行，不需要守护。

## 一次性定时任务

| 任务 | unit 文件 | 频率 | 为什么要有 |
| --- | --- | --- | --- |
| 备份校验与恢复演练 | `caiwu-backup-drill.service` + `.timer` | 每月 1 日 03:30 | 「备份存在」不等于「备份能恢复」；没有定时演练就没有任何证据 |

```bash
# 安装定时器（与常驻服务一起）
sudo cp ops/systemd/caiwu-backup-drill.{service,timer} /etc/systemd/system/
sudo install -m 0600 -o caiwu -g caiwu /dev/null /etc/caiwu/backup.env   # 只读备份账号
sudo systemctl daemon-reload
sudo systemctl enable --now caiwu-backup-drill.timer
systemctl list-timers caiwu-backup-drill.timer    # 确认下次触发时间
```

> 演练脚本需要 `mysql` / `mysqldump` 客户端与一个可创建临时库的账号；
> 建议专用 `backup` 账号（`SELECT` + `CREATE`/`DROP` 限于 `caiwu_drill_%`），
> 不要直接用业务写口账号。

## 安装（人工执行）

```bash
# 1. 创建运行用户与环境文件目录
sudo useradd -r -s /usr/sbin/nologin caiwu
sudo install -d -o caiwu -g caiwu -m 0750 /etc/caiwu

# 2. 写环境文件（密钥只放这里，不进 unit 文件、不进镜像）
sudo install -m 0600 -o caiwu -g caiwu /dev/null /etc/caiwu/api.env
sudo install -m 0600 -o caiwu -g caiwu /dev/null /etc/caiwu/worker.env
sudo install -m 0600 -o caiwu -g caiwu /dev/null /etc/caiwu/scheduler.env
sudo install -m 0600 -o caiwu -g caiwu /dev/null /etc/caiwu/vnc-relay.env

# 3. 安装 unit（enable 即开机自启）
sudo cp ops/systemd/*.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay

# 4. 验证
systemctl is-enabled caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay
systemctl is-active  caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay
```

## 验证「真的会自愈」（门禁要求，不能只看 unit 存在）

```bash
# 杀掉进程，确认 5 秒内自动重启（Restart=always, RestartSec=5）
sudo systemctl kill -s SIGKILL caiwu-api
sleep 8
systemctl is-active caiwu-api     # 应为 active

# 确认开机自启
systemctl is-enabled caiwu-api    # 应为 enabled
```

**这一步必须真跑**。《重构任务文档》红线第 8 条：「未经演练就声称备份或回滚可用」
同理适用于守护——只写 unit 文件不算「守护就绪」。

## 与 `/readyz` 的配合

`readyz` 失败时**不要**重启进程（那是 `healthz` 的职责）：
- `healthz` 失败 → 进程真的死了 → systemd 重启（本目录的 `Restart=always`）
- `readyz` 失败 → 依赖故障 → 只从负载均衡摘除，**继续运行等待依赖恢复**

若把 `readyz` 接到 systemd 的 `ExecStartPost` 或探针上做重启判断，
一次 DB 抖动会重启全部实例，把局部故障放大成全站故障。
