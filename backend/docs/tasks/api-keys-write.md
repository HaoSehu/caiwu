# 批次 api-keys-write

**状态**：DONE（写入侧；调用记录**写入**仍待独立批次）
**建立**：2026-11-21

## 1. 目标

补齐 `api_keys` 域的 4 个 pending 端点（`docs/pending-by-domain.json`）：

| operationId | 方法/路径 |
| --- | --- |
| clientCreateApiKey | POST `/api/v1/client/api_keys` |
| clientUpdateApiKey | PATCH `/api/v1/client/api_keys/{id}` |
| clientDeleteApiKey | DELETE `/api/v1/client/api_keys/{id}` |
| clientListApiKeyCallLogs | GET `/api/v1/client/api_keys/{id}/call_logs` |

同域另外 3 条（list / disable / enable）此前已接线，本批不动。

## 2. 落点

| 层 | 文件 |
| --- | --- |
| 领域服务 | `internal/identity/apikey_service.go`（新增） |
| HTTP 层 | `internal/identity/apikey.go`（扩展） |
| Handler 时钟 | `internal/identity/handler_now.go`（新增） |
| 适配器（仓储 + 加密） | `cmd/adapter/identity_apikey_admin.go`（新增） |
| SQL | `db/queries/identity/api_key_admin.sql`（新增） |
| 路由 / 装配 | `cmd/api/routes.go`（4 条路由 + `buildHandlers` 增 `CryptoConfig` 参数） |

## 3. 关键裁决

### 3.1 scope 枚举以 openScopeMap 为准，不改契约生成物

`openapi.yaml` 的 `ApiKeyScope` 枚举（`service:write` / `key:manage` / `sms:write`）与
**运行期真正校验的** `cmd/api/openapi_wiring.go` 的 `openScopeMap`
（`service:operate` / `key:read` / `sms:send`）不一致。

本批按**后者**实现（`internal/identity/apikey_service.go` 的 `apiKeyScopes`），理由：
按契约枚举创出来的密钥会在开放 API 中间件处**每个端点都 403**——「创建成功但不能用」
比「创建时就报错」糟得多。

**遗留**：契约枚举的修正属于 `openapi.yaml` → `internal/gen` 的生成物变更，
不在本批边界内，需单独立项。

### 3.2 `name` 长度按列宽 50 而非契约 64 校验

`identity_api_keys.name` 是 `VARCHAR(50)`，契约写 `maxLength: 64`。
严格模式下 51..64 字符会被 MySQL 以 1406 拒绝（500），非严格模式会静默截断。
本批按列宽返回 422。**遗留**：契约与列宽需统一（改其一）。

### 3.3 双键兼容（契约 vs 旧实现/前端）

| 位置 | 契约字段 | 旧实现/前端字段 | 本批做法 |
| --- | --- | --- | --- |
| 创建响应的明文 | `api_secret` | `secret` | **两个都给** |
| 调用记录的 IP | `ip` | `ip_address` | **两个都给** |
| 创建请求 | `scopes` 数组 | `mode`（read/readwrite） | 两者都接受，`scopes` 优先 |
| IP 白名单 | `ip_allowlist` 数组 | `allowed_ips` 整段文本 | 两者都接受并合并 |

双键只是过渡：等前端 cutover 后删掉旧键（登记在 `QUEUE.md`）。

### 3.4 写路径独立降级

`HandlerDeps.APIKeyAdmin` 可为 nil（缺 APP_KEY 时装配层不构造它）。
此时**只有** create / update / delete / call_logs 四条不挂载，
list / disable / enable 仍可用——它们不碰密文。

这与「开放 API 整组 503」是不同粒度的降级，理由见 `apikey.go` 文件头。

### 3.5 调用记录端点目前返回**真实数据源的空集**

`identity_api_call_logs` 表存在（000037），但**写入侧尚未实现**：
开放 API 链路没有「调用记录中间件」。因此本批的 `call_logs` 端点
查询逻辑正确、分页正确、越权 404 正确，但在写入侧落地前**永远返回空列表**。

**这是本批已知的能力边界**，不是缺陷。写入侧见 `QUEUE.md` 的
`P6-API-CALL-LOG-WRITE`。

## 4. 验收记录

- `go build ./internal/identity/ ./cmd/api/`：通过
- `go vet ./internal/identity/ ./cmd/api/`：通过
- `go test ./internal/identity/`：通过（含新增 40+ 用例）
- `go test ./cmd/api/`：通过（路由表 4 条新增，`TestBuildHandlersWithLazyDB` 覆盖）
- `go run ./cmd/spectest`：通过（运行期 174 条路由 = spec 331 路径）
- 加密互操作：`TestLaravelCryptCipherInteropWithAPAUTH`（Go 加密 → `apauth` 生产解密器）
- `cmd/adapter` 的编译/测试在本批收尾时被**其它批次的在途改动**阻塞
  （`billing_coupon.go` 缺 `CodeExists`、`sms_write.go` 未使用变量等），
  已用隔离副本验证本批文件全部通过。

## 5. 未做（需后续批次）

1. **调用记录写入中间件**（`identity_api_call_logs` 的真实数据来源）；
2. **90 天保留清理**（Go 侧无 scheduler；`open-api:prune-call-logs` 的 Go 版本）；
3. **`GET /open/call_logs`**（`routes.go` 里仍是 `wired=false` 的 503）；
4. **审计落库**（旧实现 create/delete 用 `writeStrict` 语义；本批未接
   `platform/audit.Writer` 的适配器，密钥创建/删除**暂无审计行**）；
5. **契约收敛**：scope 枚举、`name` maxLength、双键、call_logs 的筛选参数；
6. **前端 cutover** `/v2/client/api-keys` → `/api/v1/client/api_keys`
   （路径是连字符 vs 下划线，属 QUEUE #9）。

## 6. 越权与安全口径

- 所有按主键的 SQL **都带 `user_id`**；0 行统一映射 `ErrAPIKeyNotFound` → 404。
- 越权与不存在**同形**（同一个哨兵、同一段文案），不提供枚举探测面。
- 明文只在 Create 响应出现一次；`secret_ciphertext` **从不出现在任何
  控制台查询的 SELECT 里**（`api_key_admin.sql` 的注释与用例双重钉住）。
- 加密复用 Laravel 信封（`base64(json{iv,value,mac,tag})`，
  MAC = HMAC-SHA256(iv_b64 || value_b64)），与 `platform/apauth` 的解密
  **双向互操作**已由用例证明。
