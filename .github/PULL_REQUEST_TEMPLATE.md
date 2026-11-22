## 关联 Issue

<!-- 填写关联的 Issue 编号，如 #123；无则填「无」 -->

## 改动摘要

<!-- 简要描述本次改动内容与目的，按子任务分点列出 -->

-
-

## 影响范围

- [ ] `backend`（Go API、领域服务、仓储层、迁移）
- [ ] `frontend-admin-v4`（管理端）
- [ ] `frontend-user-v3-www`（官网与用户入口）
- [ ] `frontend-user-v4-console`（用户控制台）
- [ ] `app_flutter`（Android App）
- [ ] `shared`（跨端共享）
- [ ] `.github`（CI、审查配置、模板）
- [ ] `old_backend`（Laravel 旧后端，**只读参考**）

## 如何测试（Testing）

<!-- 必填。写清楚：执行了哪几条命令、结果如何；涉及 UI 的贴截图或预览链接；涉及接口的给出请求与响应 -->

```powershell
# 示例
npm run build:api
npm run test:api
npm run typecheck:frontends
```

验证结果：

- [ ] Go：`npm run build:api && npm run test:api`
- [ ] 前端：`npm run typecheck:frontends && npm run lint:frontends`
- [ ] 契约：改了 openapi/字段时 `npm run gen:api-types` 已重跑且无多余 diff
- [ ] 已追加 / 调整测试（无需变更请说明原因）

## 风险（Risk）

<!-- 必填。按"后果"描述，不是按"改动大小" -->

| 问题                                     | 回答    |
| ---------------------------------------- | ------- |
| 这次改动最坏会错成什么样？               |         |
| 是否触碰资金、鉴权、迁移、CI？           | 是 / 否 |
| 爆炸半径多大（单用户 / 单租户 / 全站）？ |         |
| 有什么是这次**没有**验证到的？           |         |

## 如何回滚（How to revert）

<!-- 必填。不能只写"git revert"，要说明回滚后的状态是否自洽 -->

- [ ] 纯代码改动，`git revert` 即可，无数据副作用
- [ ] 含迁移：回滚方式（`migrate down` / 只能向前修复）与理由：
- [ ] 含功能开关：开关名与关闭后行为：
- [ ] 含配置变更：需要同步恢复的配置项：

回滚后需要手动补做的步骤（若有）：

## 审查

<!-- 审查规则见 .github/REVIEW.md；路径负责人见 .github/CODEOWNERS -->

- [ ] 审查报告有顶层结论（问题数或"无问题"），且没有未解决的 Important 项
- [ ] 所有审查讨论串已解决或已说明理由
- [ ] 若触碰 CODEOWNERS 高危路径（资金 / 鉴权 / 迁移 / CI），已取得**人工**批准
- [ ] 已知的 Pre-existing 问题未要求本 PR 修复，已记入遗留清单

## 提交信息格式

<!-- 遵循 Conventional Commits：类型为 Feat / Fix / Docs / Refactor / Perf / Test / Chore / CI / Build / Revert，冒号后写中文描述 -->

```
Feat:中文描述
```

## 检查清单（合并前逐项确认）

- [ ] 命名分层正确：数据库/配置/插件 slug 为 snake_case，URL 路径 kebab-case，HTTP 头与 CSS 类名未被误改
- [ ] 前端：无 UI 层直写 API、无跨模块私有引用，lint / typecheck 通过
- [ ] 后端：handler 不写 SQL，仓储逻辑只在 `cmd/adapter/`，依赖向内
- [ ] 金额一律整数分，无浮点参与运算
- [ ] 资金写操作有行锁或乐观锁 + 事务，回调/退款幂等
- [ ] 数据库变更：新迁移 + 真实 `down()` + 守卫，基线已重刷；索引变更有 EXPLAIN 或使用率证据
- [ ] API 变更：`openapi.yaml` + Go DTO + `shared/types/api/openapi.d.ts` + 前端 API 层四者同步
- [ ] 未新增质量豁免（跳过测试 / 删断言 / 放宽阈值 / 无理由 `//nolint`），未删测试
- [ ] 未手改生成物（`backend/internal/gen/**`、`backend/db/gen/**`）
- [ ] 涉及资金、鉴权、凭据的改动已显著标注
