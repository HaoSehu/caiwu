---
status: current
updated: 2026-11-22
owner: docs-governance
---

# gofmt 基线

`backend/gofmt-baseline.json` 是一份**只减不增**的欠账清单。本文件解释为什么存在、怎么维护。

## 为什么需要

仓库里有 28 个 Go 文件不符合 `gofmt`，原因是历史上没有把格式化接进任何门禁：

- import 排序不合法（`dbgen` 与 `cmd/adapter` 顺序颠倒）；
- 结构体字段未对齐；
- 混合使用 tab 与空格对齐。

如果直接把 `gofmt` 打开成阻断项，CI 会立刻全红——没人能合任何 PR，于是大家会去关掉这个检查，结果比没有更糟。

所以采用与 `old_backend/strict-types-baseline.json` 相同的策略：**存量登记，增量阻断**。

## 规则

| 情况 | 结果 |
| --- | --- |
| 新文件或改动过的文件不符合 gofmt | **CI 失败** |
| 清单内的文件被格式化掉了，但没从清单删除 | **CI 失败**（防烂尾） |
| 清单内的文件从仓库删除了，但没从清单删除 | **CI 失败** |
| 清单内的文件仍然未格式化 | 通过（已知欠账） |

第 2、3 条是关键：没有它们，清单会永远留着，慢慢变成"这里就是可以不遵守格式"的借口。

## 怎么消耗一个条目

```powershell
cd backend
gofmt -w path/to/file.go
# 然后从 backend/gofmt-baseline.json 的「文件」数组里删掉对应行
```

一次可以处理多个文件。处理完跑：

```powershell
npm run lint:api
```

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

基线清单就是在后者（干净 LF 检出）里生成的，共 28 个文件。

## 与 golangci-lint 的关系

**gofmt 检查不在 `.golangci.yml` 里，而在 `.github/scripts/check-gofmt-baseline.mjs`。**

先说结论，再说原因。这个选择是被实测逼出来的，不是偏好：

| 跑在哪 | 报出的文件数 | 与真实欠账（28 个）的交集 |
| --- | --- | --- |
| golangci-lint（Windows 工作区，CRLF） | 17 | **0** |
| 本脚本（git 索引，LF） | 28 | 28 |

在 Windows 上，`golangci-lint` 的 `gofmt` 读的是工作区文件（CRLF），于是报出的 17 个是**纯误报**——它们在索引里都是合格的 LF 内容；同时真正欠账的 28 个，它一个都没报出来。两个集合的交集为空。

也就是说：把 `gofmt` 加进 `.golangci.yml`，在 Windows 上会让检查变成噪音（挡住合格的文件），在 Linux CI 上又会因为 exclude-rules 必须逐个列出 28 条路径而变得极难维护。与其做一份双源头、两边都不对的配置，不如只留一个能正确判定的实现。

脚本的做法：从 `git show :<path>` 读索引内容（索引一律 LF），喂给 `gofmt -l`。这在 Windows 和 Linux 上结果一致，也正好等于 CI 看到的内容。

代价是它不在 `golangci-lint run` 的输出里，需要单独一条 CI step。已加在 `reconstruction-ci.yml` 的 `gofmt` job。

## 什么时候可以删掉这套机制

清单清空之后。届时删掉：

- `backend/gofmt-baseline.json`
- `.github/scripts/check-gofmt-baseline.mjs`
- `.github/workflows/reconstruction-ci.yml` 里的 `gofmt` job
- 本文件

清单清空后，检查会自动退化为"全量 gofmt"——脚本在基线为空时就是普通的全量校验，不需要额外配置。
