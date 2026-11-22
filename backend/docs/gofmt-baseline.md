---
status: current
updated: 2026-11-22
owner: docs-governance
---

# gofmt 基线

`backend/gofmt-baseline.json` 曾是一份**只减不增**的欠账清单，用来让 gofmt 检查在不弄红 CI 的前提下上线。

**当前状态：清单已清空（0 条）。gofmt 已全量生效。**

## 历史：这套机制为什么存在过

仓库曾有 28 个 Go 文件不符合 `gofmt`，原因是历史上没有把格式化接进任何门禁：

- import 排序不合法（`dbgen` 与 `cmd/adapter` 顺序颠倒）；
- 结构体字段未对齐；
- 混合使用 tab 与空格对齐。

如果当时直接把 `gofmt` 打开成阻断项，CI 会立刻全红——没人能合任何 PR，于是大家会去关掉这个检查，结果比没有更糟。所以采用「存量登记、增量阻断」：清单内的文件豁免，清单外的一律检查，且清单条目被修好却未删除也要失败（防烂尾）。

28 个已全部格式化，机制完成使命。

## 当前的行为

`.github/scripts/check-gofmt-baseline.mjs` 在基线为空时退化为**普通的全量 gofmt 校验**：`backend/` 下每个受版本控制的 `.go` 文件都必须符合 gofmt。

清单文件保留（内容为空数组）而不是删除，原因：脚本读不到文件会报错退出，留一个空清单比给脚本加「文件不存在则视为空」的分支更简单，也留下了这个机制曾经存在的记录。

## 一个必须注意的坑

`gofmt -l` 在 Windows 工作区会把**正确格式**的文件也列出来——因为工作区文件是 CRLF，而 gofmt 按 LF 判断。仓库的 `.gitattributes` 已声明 `* text=auto eol=lf`，所以**git 索引里存的是 LF**，CI 在 Linux 上看到的内容是正确的。

判断某个文件是否真的不合格式，必须用索引内容：

```powershell
git show :backend/cmd/api/routes.go | gofmt -l /dev/stdin
```

或者干脆在干净检出里跑：

```powershell
git archive HEAD backend | tar -x -C /tmp/check
cd /tmp/check/backend && gofmt -l .
```

脚本读的就是 `git show :<path>`（索引内容），因此在 Windows 和 Linux 上判定一致。

## 为什么不用 golangci-lint 的 gofmt

因为它在 Windows 上不可用。实测：

| 跑在哪 | 报出的文件数 | 与真实欠账（28 个）的交集 |
| --- | --- | --- |
| golangci-lint（Windows 工作区，CRLF） | 17 | **0** |
| 本脚本（git 索引，LF） | 28 | 28 |

golangci-lint 读工作区文件，在 Windows 上报的全是误报，真实欠账一个都没抓到。所以 gofmt 检查独立成一个 CI job，不进 `.golangci.yml`。

## 本地怎么格式化

```powershell
cd backend
gofmt -w .
```

注意 `gofmt -w .` 会写 CRLF 到工作区（Windows），但 `git add` 时 `.gitattributes` 会归一为 LF，所以不影响仓库内容。

## 什么时候可以删掉这套机制

现在就可以，但没必要。若将来要清理：

- 删 `backend/gofmt-baseline.json`（脚本读不到文件会退出 2，需要同时改脚本的 `readBaseline` 让缺文件视为空）
- 删 `.github/scripts/check-gofmt-baseline.mjs` 与 `reconstruction-ci.yml` 的 `gofmt` job
- 删本文件

若保留（推荐），它就是一个零维护的全量 gofmt 门禁。
