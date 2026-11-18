# 执行卡：P4 三个 React 前端（全用 Arco Design）

> 状态：**选型已定，待开工**
> 决策日期：2026-11-17

## 一、选型（用户 2026-11-17 裁决）

| 项 | 选择 | 依据 |
| --- | --- | --- |
| UI 组件库 | **@arco-design/web-react 2.66.18** | 用户裁决「全用 arco」；admin 端旧系统已用 `@arco-design/web-vue 2.59`，视觉体系可延续 |
| 框架 | React 19.3.1 | 当前稳定版；Arco peerDeps 为 `react >=16`，兼容 |
| 构建 | Vite 8.3.8 | 用户裁决；比 webpack 快，配置更少 |
| 路由 | React Router 7 | 官方最新，支持 data router |
| 服务端状态 | TanStack Query v5 | 缓存/重试/失效策略成熟，避免手写 loading/error |
| 客户端状态 | Zustand | 轻量，无 Provider 地狱；只放 UI 态与登录态 |
| 类型 | TypeScript 5.x strict | 「禁 any」写进 tsconfig |
| 样式 | Arco 内置 + CSS Modules | **不引入 Tailwind**（与 Arco 的 token 体系冲突） |

## 二、三端划分（ADR-001）

| 端 | 旧目录（只读） | 新目录 | 核心模块 |
| --- | --- | --- | --- |
| 管理后台 | `frontend-admin-v4/` | `reconstruction/frontend/admin/` | 用户/订单/财务/内容/短信/工单 |
| 用户中心 + 云控制台 | `frontend-user-v4-console/` | `reconstruction/frontend/console/` | 账单/资源/控制台/VNC |
| 官网 | `frontend-user-v3-www/` | `reconstruction/frontend/www/` | 产品展示/下单/登录入口 |

**ADR-001 边界**：`frontend-console-v5` 不重建，能力并入 `console`。但**跨站登录态（SSO）必须单独设计**——
合并 SPA ≠ 解决 `.coyjs.cn` Cookie 共享问题。见 `docs/design/p1/SSO-SESSION-REVOKE.md`。

## 三、目录结构（三端一致）

```
reconstruction/frontend/<端>/
├── package.json
├── tsconfig.json          # strict: true, noUncheckedIndexedAccess: true
├── vite.config.ts
├── index.html
├── .eslintrc.cjs          # 禁 any、禁 console.log
└── src/
    ├── main.tsx           # Arco ConfigProvider + QueryClientProvider + RouterProvider
    ├── router.tsx
    ├── api/               # 按域分文件，类型从 OpenAPI 生成
    │   ├── client.ts      # fetch 封装：RFC 9457 problem+json 解析
    │   └── finance.ts
    ├── features/          # 按业务域垂直切分（不按类型横切）
    │   └── <domain>/
    │       ├── components/
    │       ├── hooks/
    │       └── pages/
    ├── shared/            # 跨域复用：布局、权限、格式化
    │   ├── layout/
    │   ├── auth/          # 权限码守卫
    │   └── format/        # 金额：分 → 元（整数运算）
    └── styles/
```

**禁止**：`components/` 全局大杂烩、`utils/` 万能文件、`services/` 与 `api/` 并存。

## 四、硬约束

| 约束 | 说明 |
| --- | --- |
| **金额显示** | 后端传整数分，前端用整数运算格式化；**禁止** `parseFloat` / `toFixed` 做金额计算 |
| **错误处理** | 解析 RFC 9457 `application/problem+json` 的 `type`/`title`/`detail`；**不用** `code=0` 信封 |
| **鉴权** | 权限码来自 JWT claims；`IDN_FORBIDDEN` 时跳转而非弹窗 |
| **分页** | 按 `API-DESIGN §1.2`：`data` 是数组，元数据在 `pagination` 对象 |
| **不复制旧 UI** | 不复刻 Vue 组件与 TDesign 视觉；用 Arco 重建，遵循「平实移动端列表流」（记忆：禁止渐变头/浮卡/发光） |
| **不引入 ORM/状态库冲突** | 不混用 Redux + TanStack Query；服务端状态只走 Query |

## 五、验证命令

```powershell
cd reconstruction/frontend/<端>
npm ci
npx tsc --noEmit          # 必须 0 错误
npm run lint              # 必须 0 warning
npm run build             # 必须成功，产物 < 2MB gzip
npx playwright test       # E2E（从旧端迁移关键用例）
```

## 六、分阶段（避免一次写太多）

| 阶段 | 内容 | 验收 | 状态 |
| --- | --- | --- | --- |
| P4-1 | **admin** 骨架 + 登录 + 用户列表 | tsc/lint/build 全绿；登录 E2E 通 | **DONE**（tsc 0 / lint 0 / build OK / E2E 8 例通过） |
| P4-2 | **admin** 财务/订单模块 | 列表+详情+操作幂等 | TODO |
| P4-3 | **console** 骨架 + 账单 + 资源 | 同上 | **部分完成**：骨架 + finance 域（余额/流水）；services/settings 待做 |
| P4-4 | **console** VNC 控制台 | 从 `frontend-user-v4-console/public/vnc/core/` 迁移（42 文件逐字节一致） | TODO |
| P4-5 | **www** 官网 | 产品展示 + 下单入口 | **部分完成**：骨架 + 产品列表；下单入口待做 |
| P4-6 | 三端 E2E 全绿 | 门禁第 6 条 | TODO |

### P4-1 实测回执（2026-11-17）

```
npx tsc --noEmit          → 0 错误
npx eslint src --max-warnings 0 → 0 问题
npx vite build            → 成功，gzip 291KB
npx playwright test --project=chrome → 4 passed
npx playwright test --project=edge   → 4 passed
```

**浏览器策略**：用系统已装的 Chrome/Edge（`channel: 'chrome' | 'msedge'`），
**不下载** Playwright 自带 Chromium（用户指出的浪费）。

**E2E 覆盖的四个关键点**：
1. 未登录访问受保护页 → 跳转登录
2. 登录成功 → 进入用户列表
3. **金额整数分格式化**（123456 分 → ¥1,234.56；-500 → -¥5.00）
4. **problem+json 的 detail 展示**（而非 title 或裸 code）

## 七、⚠️ 开工前置（未满足则 BLOCKED）

| 前置 | 状态 | 说明 |
| --- | --- | --- |
| `P4-INDEPENDENT-SITE` | **未确认** | 云控制台是否需要独立站点/域名。ADR-001 说「若需要则重审」，**必须先问业务方** |
| 后端 API 契约 | **部分就绪** | finance 有代码无 HTTP handler；billing 等域未开工。前端只能按 `API-DESIGN.md` 造 mock |
| OpenAPI 规格 | **未生成** | `oapi-codegen.yaml` 已配，但 spec 未产出 → 前端类型无法自动生成，需手写并标注「待生成后替换」 |

**结论**：前端可以**先搭骨架与设计系统**，但**不能**声称「对接完成」——后端契约未落地。

## 八、回滚

```bash
rm -rf reconstruction/frontend/<端>
```
三端都是新增目录，删除即可；旧前端未动。
