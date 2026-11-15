## 关联 Issue

<!-- 填写关联的 Issue 编号，如 #123；无则填「无」 -->

## 改动摘要

<!-- 简要描述本次改动内容与目的，按子任务分点列出 -->

-
-

## 影响范围

- [ ] `backend`（Laravel API、业务服务、插件、Artisan 命令）
- [ ] `frontend-admin-v4`（管理端）
- [ ] `frontend-user-v3-www`（官网与用户入口）
- [ ] `frontend-user-v4-console`（用户控制台）
- [ ] `app_flutter`（Android App）
- [ ] `shared`（跨端共享）

## 验证

<!-- 按受影响范围执行最小验证并填写结果 -->

- [ ] `backend`：`composer analyse && composer format:check`
- [ ] `backend`：`php artisan test`
- [ ] `frontend-admin-v4`：`npm run build`
- [ ] `frontend-user-v3-www`：`npm run build`
- [ ] `frontend-user-v4-console`：`npm run build`
- [ ] `app_flutter`：`flutter analyze && flutter test && dart run tool/check_no_webview.dart && dart run tool/check_visual_rules.dart`
- [ ] `shared`：`npm run typecheck:shared && npm run test:shared`

验证结果说明：

## 提交信息格式

<!-- 遵循 Conventional Commits：类型为 Feat / Fix / Docs / Refactor / Perf / Test / Chore / CI / Build / Revert，冒号后写中文描述 -->

```
Feat:中文描述
```

## 测试补充

<!-- 前端变更是否已追加对应 e2e 测试；后端变更是否已补充或调整单元测试 -->

- [ ] 已追加 / 调整测试
- [ ] 无需测试变更（说明原因）

## 风险与注意事项

<!-- 数据库迁移、上线 / 回滚风险、破坏性变更、待办事项等 -->

## 检查清单（合并前逐项确认）

- [ ] 命名分层正确：数据库/配置/插件 slug 为 snake_case，URL 路径 kebab-case，HTTP 头与 CSS 类名未被误改
- [ ] 前端：无 UI 层直写 API、无跨模块私有引用，lint / typecheck 通过
- [ ] 后端：Controller 不碰 Repository、不返回 Model，依赖向内
- [ ] 数据库变更：新迁移 + 真实 `down()` + 守卫，基线已重刷；索引变更有 EXPLAIN 或使用率证据
- [ ] API 变更：`/api/v2/` + kebab-case、信封统一、分页字段统一，Apifox 已双向同步并回读
- [ ] 未新增质量豁免（phpstan / strict-types / migrations 基线不得变宽），未删测试
- [ ] 涉及资金、鉴权、凭据的改动已显著标注

