---
status: current
updated: 2026-11-22
owner: docs-governance
---

# Git 规范

## 分支

| 类型 | 命名 | 用途 |
| --- | --- | --- |
| 主干 | `main` | 始终可部署 |
| 功能 | `feat/<简短描述>` | 新功能 |
| 修复 | `fix/<简短描述>` | bug 修复 |
| 重构 | `refactor/<简短描述>` | 不改行为 |
| 紧急 | `hotfix/<简短描述>` | 生产问题 |

## 提交信息

采用 Conventional Commits：

```
<type>(<scope>): <subject>

[可选的正文：为什么改，不是改了什么]
```

| type | 用途 |
| --- | --- |
| `feat` | 新功能 |
| `fix` | 修复 |
| `refactor` | 重构（不改行为） |
| `docs` | 文档 |
| `test` | 测试 |
| `chore` | 构建、依赖、配置 |
| `perf` | 性能 |

**示例**
```
fix(finance): 校准与审计统一现金口径，消除账实误报
feat(console): 服务流水接入 Go API
refactor(adapter): 抽出统一的响应信封
```

- subject 用小写开头，不加句号
- 正文说明**为什么**，不要复述 diff
- 不写「修复了 issue #123」这类会随仓库迁移失效的引用

## 提交前

- 按 [standards/README.md](README.md) 的自检清单逐项检查
- 不提交：`.env`、凭据、`node_modules`、构建产物、临时文件
- 大改动拆成可独立理解的提交

## PR

- 标题与提交信息同格式
- 描述按模板填写四段：**如何测试（Testing）/ 风险（Risk）/ 如何回滚（How to revert）/ 改动摘要**
- 涉及 API/DB 变更的，必须列出同步更新的文档
- 不自动 merge，等人工确认
- 审查规则见 [code-review.md](code-review.md)；路径负责人见 `.github/CODEOWNERS`
- 资金、鉴权、迁移、CI 路径的改动**必须人工批准**，AI 审查不能替代

## 回滚

- 优先用 `git revert`（生成反向提交），不 `reset --hard`
- 已推送的提交**禁止** amend / force push（除非明确要求且已确认无人依赖）
- 生产回滚见 [deployment/rollback.md](../deployment/rollback.md)

## 禁止

- 禁止提交 `backend/internal/gen/**` 与 `backend/db/gen/**` 的手工修改
- 禁止在提交信息里写密钥或内网地址
- 禁止 `--no-verify` 跳过钩子（钩子失败应查根因）
