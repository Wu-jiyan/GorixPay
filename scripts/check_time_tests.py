#!/usr/bin/env python3
"""扫描测试里的「绝对日期字符串」+「生产代码用真实时钟」组合。

为什么要这个检查：硬编码日期本身不危险，危险的是它被传给一段按 time.Now()
相对计算的业务逻辑。这种测试写的时候是对的，跨过某一天之后必然挂，而 CI 当时
是绿的——本仓库已经踩过两次（huifu 退款 req_date、device cleanup 30 天阈值）。

判据（两条同时成立才报）：
  1. 测试文件里出现形如 "2026-11-10" 的绝对日期字符串
  2. 该测试通过 HTTP 打到某个在内部用 time.Now 自建 Service 的包

第 2 条难以静态精确判定，所以退一步：报出所有「测试里有绝对日期」且「所属包的
生产代码里有 time.Now 兜底」的位置，人工确认。这会把危险点缩小到个位数。
"""

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

DATE_RE = re.compile(r'"20\d{2}-\d{2}-\d{2}')
# 只看「传给外部」的形态：JSON 字段或 query 参数
PAYLOAD_RE = re.compile(r'"(before|from|to|created_from|created_to|start|end|date|roll_date)"\s*:\s*"20\d{2}-\d{2}-\d{2}')
NOW_RE = re.compile(r'time\.Now')

# 已人工确认安全的组合。加到这里等于声明「这个绝对日期不参与相对 now 的判断，
# 只是业务数据」。新增条目必须在 commit message 里说明理由。
#
# 格式：(测试文件相对路径, 载荷字段名)
REVIEWED_SAFE = {
    # channelops 的 roll_date / from / to 是显式入参：业务上就是「给这几天生成
    # 轮询表」，与「现在」无关；service.now() 只用来填 CreatedAt。
    ("internal/channelops/http_test.go", "roll_date"),
    ("internal/channelops/http_test.go", "from"),
    ("internal/channelops/http_test.go", "to"),
    # device 的 before 参与 30 天新鲜度判断，但测试已经通过 Deps.Now 注入了固定
    # 时钟（2026-11-14），所以日期相对关系是恒定的，不会随日历漂移。
    ("internal/device/http_test.go", "before"),
}

findings = []

for test_file in ROOT.rglob("*_test.go"):
    if "vendor" in test_file.parts:
        continue
    text = test_file.read_text(encoding="utf-8", errors="ignore")
    payload_hits = list(PAYLOAD_RE.finditer(text))
    if not payload_hits:
        continue

    package_dir = test_file.parent
    prod_now = []
    for prod_file in package_dir.glob("*.go"):
        if prod_file.name.endswith("_test.go"):
            continue
        prod_text = prod_file.read_text(encoding="utf-8", errors="ignore")
        if NOW_RE.search(prod_text):
            prod_now.append(prod_file.name)

    if not prod_now:
        continue

    rel_path = str(test_file.relative_to(ROOT)).replace("\\", "/")
    for hit in payload_hits:
        field = hit.group(1)
        if (rel_path, field) in REVIEWED_SAFE:
            continue
        line = text[: hit.start()].count("\n") + 1
        findings.append((test_file, line, hit.group(0), ", ".join(prod_now)))

if not findings:
    print(f"OK: 没有发现未确认的「绝对日期 + 真实时钟」组合（白名单 {len(REVIEWED_SAFE)} 条）")
    sys.exit(0)

print(f"发现 {len(findings)} 处未确认的「绝对日期 + 真实时钟」组合：")
print()
for test_file, line, snippet, prod in findings:
    rel = test_file.relative_to(ROOT)
    print(f"  {rel}:{line}")
    print(f"    载荷: {snippet}")
    print(f"    同包生产代码里出现 time.Now: {prod}")
    print()

print("判断方法：")
print("  - 生产代码用这个日期做「相对现在」的判断（阈值、新鲜度、过期）→ 危险，测试会随日历过期")
print("  - 生产代码只把这个日期当业务数据存起来（CreatedAt、查询范围）→ 安全，加进 REVIEWED_SAFE")
print()
print("确认安全的，在本脚本的 REVIEWED_SAFE 里加一行，并在 commit message 说明理由。")
sys.exit(1)