#!/usr/bin/env python3
"""把指定的 operationId 在 api/openapi.yaml 里标记为 x-implemented: true。

用法：
    python scripts/mark_implemented.py adminCreateProduct adminUpdateProduct ...

为什么需要这个脚本：
手工改 openapi.yaml 容易漏（27 个端点要改 27 处），而漏改会让
`cmd/spectest` 报「运行期路由在 spec 中未标 x-implemented」，甚至让
`verifyRouteTable` 在装配期 panic。

为什么用 operationId 而不是路径：
一个路径可能对应多个 operation（GET + POST）。按路径改会一次改掉两个，
而它们可能只实现了其中一个。
"""

import io
import re
import sys


def main(ops):
    path = "api/openapi.yaml"
    lines = io.open(path, encoding="utf-8").read().split("\n")

    missing = []
    changed = 0

    for op in ops:
        # 找 operationId 所在行
        idx = next(
            (i for i, l in enumerate(lines) if l.strip() == "operationId: " + op),
            None,
        )
        if idx is None:
            missing.append(op)
            continue

        # x-implemented 必须紧跟其后（同一 operation 块，8 空格缩进）
        found = None
        for j in range(idx + 1, min(idx + 12, len(lines))):
            s = lines[j].strip()
            if s.startswith("x-implemented:"):
                found = j
                break
            # 缩进变浅说明已经出了这个 operation
            if lines[j].strip() and not lines[j].startswith("      "):
                break

        if found is None:
            missing.append(op + "(no x-implemented)")
            continue

        if lines[found].strip() == "x-implemented: true":
            continue  # 已经是 true

        lines[found] = lines[found].replace("false", "true")
        changed += 1

    io.open(path, "w", encoding="utf-8", newline="").write("\n".join(lines))

    print(f"标记 {changed} 个，已是 true 或被跳过 {len(ops) - changed - len(missing)} 个")
    if missing:
        print("未找到：", ", ".join(missing))
        return 1
    return 0


if __name__ == "__main__":
    if len(sys.argv) < 2:
        print(__doc__)
        sys.exit(2)
    sys.exit(main(sys.argv[1:]))
