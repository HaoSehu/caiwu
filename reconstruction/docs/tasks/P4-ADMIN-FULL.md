# P4-ADMIN-FULL：管理端全量迁移（后端补接口 + 前端迁页面）

## 目标
把 frontend-admin-v4（106 页面 / 50 路由 / 10 模块）完整迁移到
reconstruction/frontend/admin，**缺失的后端接口同步补齐**。

## 关键事实
- 旧站 Arco Pro 底座，Vue 3 + @arco-design/web-vue
- 新站 React 19 + @arco-design/web-react（组件语义相近，但仍需重写）
- 后端现有 27 条 admin 路由，覆盖约 40%

## 批次划分（按「后端就绪度」排序）

### B1 users 增强（后端已就绪）
- 用户列表已有；补：详情、服务控制台、实名审核
- 路由：/identity/users/:id, /identity/users/:id/services, /identity/verifications

### B2 content 补全（后端部分就绪）
- 已有 articles；补：site-info（站点配置）、site-hero（首页轮播）、
  media-library（媒体库）
- 后端需新增：site_settings / site_hero_slides / media_files 三张表 + CRUD

### B3 products 补全（后端部分就绪）
- 已有列表；补：create/edit（商品编辑）、specs（规格）、cpu-models、
  traffic-packages、suppliers（商品-供应商绑定）
- 后端需新增：商品写路径、规格表 CRUD、CPU 型号、流量包

### B4 finance 全量（后端零支持）
- orders（普通/续费/升级）、invoices、recharges、报表（新客户/产品收入/续费/升级）
- 后端需新增：orders 查询、invoices 管理端、recharges、4 张报表聚合

### B5 marketing 全量（后端零支持）
- member-levels、promotion-ambassadors、marketing-groups、coupons、
  coupon-campaigns、referral/rewards/withdrawals
- 后端需新增：对应 7 个域能力

### B6 system 日志（后端零支持）
- logs/activity、logs/runtime、logs/admin-logins、logs/api
- 后端需新增：审计日志表 + 4 类查询

### B7 dashboard + settings（后端零支持）
- 首页看板（指标聚合）、系统设置
- 后端需新增：dashboard 聚合接口、settings KV

## 硬约束
- 金额整数分；ID 字符串；RFC 9457；/api/v1
- 资金写操作必须行锁/乐观锁 + 事务 + 幂等
- 跨域只能经 api.go
- 单批 diff 尽量 ≤400 行（超限按功能边界拆，不为规避预算拆分）
- 禁止新增质量豁免

## 每批验收
- 后端：build/vet/lint/test 全 0，spectest 通过
- 前端：tsc 0、eslint 0、build 通过、E2E 覆盖新页面
- 端到端：真实后端 + 真实 DB 跑通至少一条写路径

## 顺序说明
B1 最快见效；B4/B5/B6/B7 是纯新增后端能力，工作量最大。
建议按 B1 → B2 → B3 → B4 → B5 → B6 → B7 推进，每批独立可验收。
