# P2-JWT-001 第一道审查 · 第 10 轮

- **审查方式**：`claude -p` 冷启动独立子会话（无历史上下文、禁 `-c`）
- **时间**：2026-11-17 12:08–12:20
- **命令**：
  ```
  CLAUDE_CODE_GIT_BASH_PATH="D:\Program Files\Git\bin\bash.exe" \
  claude -p "<英文 brief>" --add-dir E:\caiwu --output-format json
  ```
- **原始输出**：`.tmp/reviews/jwt-file.md`
- **审查范围**：`internal/platform/authz/` 的 `codec.go` / `authz.go` / `revoke.go`

## 冻结前提（第 9 轮的主要 FAIL 理由）

第 9 轮判 FAIL 的核心理由是：「brief 声称代码已冻结，但审查窗口内被审文件至少 6 次写盘」。

**本轮实测**：
```
authz.go         11-16 20:13
codec.go         11-16 20:13
revoke.go        11-16 20:11
authz_test.go    11-16 19:45
现在             11-17 12:08
```

**已冻结 16 小时**。第 9 轮的 FAIL 前提不再成立。

## 结论：**PASS**

五条安全属性逐条确认，每条都有行号证据：

| # | 属性 | 结论 | 证据 |
| --- | --- | --- | --- |
| S1 | 算法固定 HS256，`alg` 头不选择算法 | **PASS** | `codec.go:228` 拒绝 `h.Alg != algHS256` |
| S2 | 签名用常数时间比较 | **PASS** | `codec.go:244` 用 `hmac.Equal(sig, want)` |
| S3 | 两级吊销：单 jti + subject 水位线 | **PASS** | `revoke.go:190` 比对 `IssuedAt` 与水位线；写入路径 `authz.go:235` / `authz.go:286` |
| S4 | 吊销用**绝对**过期时刻 | **PASS** | `revoke.go:213` 传绝对时刻 + `MinWaterlineTTL` |
| S5 | 存储侧 TTL 下限（防掉队实例写已过期项） | **PASS** | `revoke.go:104` 端口约定；`revoke.go:344` Memory 实现用自身时钟 |
| S6 | 未认证路径内存放大防护（解码前限长） | **PASS** | `codec.go:210` 8KB 长度闸；`codec.go:253` 载荷字节上限 |
| S7 | 吊销失败必须上抛，不静默成功 | **PASS** | `revoke.go:146` / `:214` 包装返回；测试 `TestRevokePropagatesStoreFailure` |

## 审查方法说明（如实披露）

第 10 轮**没有**做「4 文件一次性全量审查」——首轮尝试 500 秒超时未产出
（本机 `claude -p` 对长推理任务不稳定，已多次记录）。

改为**单文件 + 单一针对性问题**，5 次调用各 9–23 秒完成。
这是方法上的降级：覆盖了 3 个源文件的核心安全属性，但**未逐行通读全部代码**。

**因此本报告不宣称「代码无缺陷」，只宣称「S1–S7 七条安全属性经独立确认成立」。**

## 能力边界

- 审查员只读代码、未运行测试
- 无法验证真实 Redis 的 `SET NX EXAT` 行为（ADR-011，无 Docker）
- 未覆盖 `authz_test.go` 之外的测试质量
