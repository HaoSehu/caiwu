---
status: current
updated: 2026-11-22
owner: docs-governance
---

# Vue 开发规范

三端统一：Vue `^3.5.18` · Vue Router `^4.6.0` · Pinia `^3.0.4` · TypeScript `~5.4.3` · Vite `^6.2.2`

## 组件写法

- 一律 `<script setup lang="ts">`
- **不使用** Options API（`vue-options-api-best-practices` 技能仅作参考，不采用）
- Props 用 `defineProps<{...}>()`，事件用 `defineEmits<{...}>()`

## 状态管理边界

| 类型 | 方案 | 例子 |
| --- | --- | --- |
| **本地 UI 状态** | Pinia | 侧栏折叠、主题、筛选条件 |
| **服务端数据** | 组件的 `ref` + 显式加载函数 | 账单列表、服务详情 |

**vue-query 未引入**：项目当前**没有** `@tanstack/vue-query`。服务端状态由各页面的 composable 自行管理（如 `useTickets`、`useConsoleTabs`）。如需引入，先写 ADR 评审，不得直接加入依赖。

## API 层

```
src/api/domains/<域>.ts    端点定义（薄封装）
src/domains/<域>/*.ts      数据读取、校验、聚合
src/pages/<页面>/          页面与组件
```

**硬规则**
- API 层只拼 URL 与解包，不做业务计算
- 响应校验必须严格：字段缺失/类型错误**抛错**，不静默兜底
- 金额用整数分（`number`），不用浮点
- ID 保持十进制字符串，不 `Number()`

## 目录约定

```
src/
├── api/domains/     端点定义
├── domains/         领域逻辑（composable）
├── pages/           页面
├── layouts/         布局
├── router/modules/  路由
├── store/modules/   Pinia
├── types/           类型
├── utils/           工具
└── composables/     通用 composable
```

## 错误与空态

- 加载失败显示 **`--`** 或错误提示，**不显示 `0`**
- 空数组用 `[]`，不用 `null`
- 失败态必须可重试，不得无限转圈

## 验证

```powershell
npm run typecheck:<端名>
npm run lint:<端名>
npm run test:unit --workspace caiwu-user-v4-console
```

## 与后端的契约

- 类型来源：`shared/types/api/openapi.d.ts`（生成物，禁改）
- 改字段时四者同步：`openapi.yaml` → Go DTO → `gen:api-types` → 前端 API 层
