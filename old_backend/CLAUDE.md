# old_backend/ — Laravel 旧后端（只读参考）

**本目录不新增功能**。迁移期只用于对照 PHP 与 Go 的行为差异。

Go 新实现在 [`../backend/`](../backend/)。

## 硬规则

- **只读**：任何修改都必须先说明理由并获得明确同意
- 新功能一律写在 `../backend/`（Go），不在此处
- 调整前先查 `../docs/architecture/module-mapping.md` 确认对应 Go 模块
- 数据库迁移不在此执行（Go 用 `../backend/db/migrations/`）

## 结构

```
app/Http/Controllers/   控制器（87 个）
app/Services/           业务服务（19 个子域）
app/Models/             Eloquent 模型
routes/                 api.php / web.php
database/migrations/    Laravel 迁移（历史）
```

## 对照方式

迁移某模块时，按此顺序读旧代码：

1. `routes/api.php` 找端点定义
2. `app/Http/Controllers/` 找控制器 → 请求校验 → 响应结构
3. `app/Services/<域>/` 找业务逻辑
4. `app/Models/` 找数据关系

**行为等价性验证**：Go 实现必须能复现 PHP 的 HTTP 状态码、响应字段、数据库写入结果。差异必须记录在 `../docs/architecture/module-mapping.md`。

<!-- TODO: 待人工确认：哪些模块已完成迁移、哪些尚未开始 -->
