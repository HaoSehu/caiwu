# P4-WWW：官网端迁移（Vue 3 + TDesign → React + Arco）

## 一、目标
把 `frontend-user-v3-www` 的 19 条路由 / 29 个页面迁移到 `frontend/www`。

**边界（用户已确认）**：结构照搬、视觉用 Arco 重做、接真实后端。
不是像素级复刻，但**信息架构、路由形状、页面间跳转、表单字段必须一致**。

## 二、范围

| 路由 | 页面 | 后端接口 |
| --- | --- | --- |
| `/` | home | `/site/product-groups` + `/site/articles` |
| `/products` | products/index | `/site/product-groups` |
| `/products/sms` | sms | 无（需确认） |
| `/products/:typeId/:groupId` | products（分组筛选） | `/site/products` |
| `/products/:typeId/:groupId/:productId` | 商品详情 | `/site/products/{id}` |
| `/products/sms/:code` | 短信详情 | 无 |
| `/about` | about | 静态 |
| `/terms` `/privacy` | legal-document | 静态 |
| `/notices` | notices | `/site/articles?kind=notice` |
| `/notices/:id` | notice-detail | `/site/articles/{slug}` |
| `/help` | help | `/site/article-categories` |
| `/help/:id` | help-detail | `/site/articles/{slug}` |
| `/seo/*` 5 条 | seo-landing | 静态文案 |
| `*` | NotFound | — |

## 三、已知的后端缺口
- 站点配置（browser_title / 备案号 / 页脚链接）无接口 → 先用常量，标注 TODO
- 短信产品（`/products/sms`）后端无对应查询 → **先做静态页**，不伪造价格
- SEO 落地页 5 份文案在旧站 `src/data/seoLanding/` → 直接搬文案

## 四、硬约束
- React 19 + Arco Design + TanStack Query + react-router 7
- 金额整数分，用 `shared/format/money.ts` 的 `formatCents`
- ID 一律字符串
- 视觉平实：无渐变头、无浮卡、无发光（项目既有方向）
- 公共站**不要求登录**，不读 claims
- 不留 any、不留无理由 //nolint

## 五、验收
- `npx tsc --noEmit` 0 错误
- `npx vite build` 通过
- `npx playwright test` 全绿（含新增页面用例）
- 每条路由可达，空数据不白屏

## 六、分批
- B1：布局 + 首页 + 商品列表/详情（核心路径）
- B2：公告/帮助/法务（内容页）
- B3：SEO 落地页 5 条 + 短信页
- B4：E2E 覆盖 + 视觉核对
