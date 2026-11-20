# API 契约索引

**契约真源**：[`backend/api/openapi.yaml`](../../backend/api/openapi.yaml)（OpenAPI 3.1，331 个 path）

**已挂路由**：[`backend/cmd/api/routes.go`](../../backend/cmd/api/routes.go) 的 `apiRoutes` 表，**109 条**。

> ⚠️ OpenAPI 里有但 `apiRoutes` 没有的端点 = **未实现**。不要凭 spec 判断功能可用。

## 路径结构

```
/api/v1/{scope}/{domain}/{resource}
```

`scope` ∈ `client` / `admin` / `site` / `open`

## 已实现端点（109 条，按域）

### catalog（7）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/site/products` | public |
| GET | `/api/v1/site/products/{id}` | public |
| GET | `/api/v1/site/product_groups` | public |
| GET | `/api/v1/client/services` | client |
| GET | `/api/v1/client/services/overview` | client |
| GET | `/api/v1/client/services/{id}` | client |
| GET | `/api/v1/client/services/{id}/power_state` | client |
| GET | `/api/v1/admin/catalog/products` | admin |

### finance（4）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/client/finance/balance` | client |
| GET | `/api/v1/client/finance/ledger` | client |
| GET | `/api/v1/client/finance/services/{serviceId}/ledger` | client |
| GET | `/api/v1/admin/finance/ledger` | admin |

### billing（9）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/client/billing/orders` | client |
| GET | `/api/v1/client/billing/orders/{id}` | client |
| GET | `/api/v1/client/billing/invoices` | client |
| GET | `/api/v1/client/billing/invoices/{id}` | client |
| POST | `/api/v1/client/billing/invoices/{id}/pay/balance` | client |
| GET | `/api/v1/admin/billing/invoices/requiring_refund` | admin |
| POST | `/api/v1/admin/billing/invoices/{id}/refund_claim` | admin |
| POST | `/api/v1/admin/billing/invoices/{id}/refund` | admin |
| POST | `/api/v1/admin/billing/invoices/{id}/offset` | admin |

**注意**：退款在权益回收未接入前返回 `409 BIL_REFUND_REQUIRES_ENTITLEMENT`。

### identity（18）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| POST | `/api/v1/client/auth/login` | public |
| POST | `/api/v1/admin/auth/login` | public |
| POST | `/api/v1/client/auth/logout` | client |
| GET | `/api/v1/client/auth/me` | client |
| PATCH | `/api/v1/client/auth/me` | client |
| POST | `/api/v1/client/auth/me/password` | client |
| GET | `/api/v1/client/api_keys` | client |
| POST | `/api/v1/client/api_keys/{id}/disable` | client |
| POST | `/api/v1/client/api_keys/{id}/enable` | client |
| PUT | `/api/v1/client/auth/me/password` | client |
| GET | `/api/v1/admin/identity/users` | admin |
| GET | `/api/v1/admin/identity/users/{id}` | admin |
| POST | `/api/v1/admin/identity/users/{id}/disable` | admin |
| POST | `/api/v1/admin/identity/users/{id}/enable` | admin |
| GET | `/api/v1/admin/identity/users/{id}/services` | admin |
| GET | `/api/v1/admin/identity/verifications` | admin |
| POST | `/api/v1/admin/identity/verifications/{id}/approve` | admin |
| POST | `/api/v1/admin/identity/verifications/{id}/reject` | admin |

### content（7）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/site/articles` | public |
| GET | `/api/v1/site/articles/{slug}` | public |
| GET | `/api/v1/site/article_categories` | public |
| GET | `/api/v1/admin/content/articles` | admin |
| POST | `/api/v1/admin/content/articles` | admin |
| PATCH | `/api/v1/admin/content/articles/{id}` | admin |
| POST | `/api/v1/admin/content/articles/{id}/publish` | admin |

### ticket（8）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/client/tickets` | client |
| POST | `/api/v1/client/tickets` | client |
| GET | `/api/v1/client/tickets/{id}` | client |
| POST | `/api/v1/client/tickets/{id}/replies` | client |
| POST | `/api/v1/client/tickets/{id}/close` | client |
| GET | `/api/v1/admin/tickets` | admin |
| POST | `/api/v1/admin/tickets/{id}/assign` | admin |
| POST | `/api/v1/admin/tickets/{id}/transition` | admin |

### notification（4）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/admin/notification/templates` | admin |
| GET | `/api/v1/admin/notification/deliveries` | admin |
| POST | `/api/v1/admin/notification/deliveries/{id}/retry` | admin |
| GET | `/api/v1/client/notifications/notice_reads` | client |

### serviceconsole（3）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/client/console/menu` | client |
| GET | `/api/v1/admin/serviceconsole/menu_profiles` | admin |
| PUT | `/api/v1/admin/serviceconsole/menu_profiles/{customerType}` | admin |

### upstream（6）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/admin/upstream/suppliers` | admin |
| POST | `/api/v1/admin/upstream/suppliers` | admin |
| GET | `/api/v1/admin/upstream/suppliers/{id}` | admin |
| POST | `/api/v1/admin/upstream/suppliers/{id}/status` | admin |
| GET | `/api/v1/admin/upstream/suppliers/{id}/bindings` | admin |
| POST | `/api/v1/admin/upstream/bindings` | admin |

## 已知缺口（OpenAPI 有、路由没有）

| 能力 | 缺什么 |
| --- | --- |
| 下单 | `POST /client/billing/orders` |
| 混合支付 | `POST /client/billing/invoices/{id}/pay/mixed` |
| 支付回调 | `POST /callbacks/{channel}` |
| 滞留预扣重放 | `POST /admin/billing/pending_restores/*` |
| 手工调账 | `POST /admin/finance/adjustments` |
| 对账差异 | `GET/POST /admin/finance/reconciliations/*` |
| 服务控制台 | `client/services/*` 22 个端点 |
| sms 全域 | 47 个端点 |
| open API | 23 个端点 |

## 响应格式

见 [../standards/api-contract.md](../standards/api-contract.md)。

## 变更规则

改任何 API 字段，四者必须同步：

1. `backend/api/openapi.yaml`
2. Go DTO（`backend/internal/<domain>/http.go`）
3. `npm run gen:api-types` → `shared/types/api/openapi.d.ts`
4. 前端 API 层
