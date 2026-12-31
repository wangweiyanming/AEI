#!/usr/bin/env python3
"""按块取并集统计 L0+L1（见 5.2.1 分层表）的语句覆盖率。

为什么不能用 `go test ./... -coverpkg=...`：
该写法会对**每个测试包**分别打印它对全部 coverpkg 的覆盖率，
得到的是多份互相独立的低值（例如 5%~12%），而不是全量并集。
正确口径是：逐包生成 profile，再按**块（file:起止位置）取并集**——
同一块被任一包覆盖到就算覆盖，然后再算语句占比。

用法：
    python scripts/cover.py            # 统计并打印
    python scripts/cover.py --gate 90  # 低于阈值则退出码非 0（CI 门禁用）
"""

from __future__ import annotations

import argparse
import glob
import os
import subprocess
import sys
import time
from collections import defaultdict

# L0 底座 + L1 治理：6.11.6 要求语句覆盖 >= 90%。
L0L1 = [
    "internal/governance/audit",
    "internal/governance/decisionchain",
    "internal/governance/iam",
    "internal/governance/isolation",
    "internal/governance/localization",
    "internal/governance/masking",
    "internal/governance/tenant",
    "internal/governance/vault",
    "internal/execution/configversion",
    "internal/execution/signoff",
    "internal/storage/cache",
    "internal/storage/object",
    "internal/storage/rdbms",
]

# L2 基础能力：6.11.6 要求 >= 80%（安全强制组件的失败路径另需 100%）。
# 逐组件登记（新增 L2 组件必须在此补录，否则不会进入门禁分母）。
L2 = [
    "internal/ml/preprocess",       # C10
    "internal/ml/postprocess",      # C11
    "internal/document/multimodal", # C22
    "internal/document/parser",     # C21
    "internal/document/embedding",   # C41
    "internal/document/chunker",     # C40
    "internal/document/docstore",    # C43
    "internal/document/indexsched",  # C45
    "internal/document/ingestor",    # C39
    "internal/document/speclib",     # C44
    "internal/document/vectorsearch",  # C42
    "internal/input/connregistry",   # C20
    "internal/input/lineage",        # C25
    "internal/input/sourceconn",     # C19
    "internal/input/transform",       # C23
    "internal/input/scheduler",       # C24（5.2.1 归 L3，门限同为 80%）
    # C73 传感器接入管理。整棵子树算一个组件：contract（契约与
    # 配置解析）/ impl/memory（台账与状态机）/ impl/configfile（真源）/
    # impl/adapters（五类骨架）。不补录的后果不是报错，是**不进分母**——
    # 覆盖率数字会好看，而新组件一行都没被门禁看过（教训 2：配了不生效）。
    "internal/input/sensor",          # C73
    # C74 实时采样与写入器。整棵子树算一个组件：contract（策略与
    # 守恒式）/ impl/sampler（采样状态机、窗口、聚合、背压）/ impl/logfile
    # （点存 / 原始帧 / 预写队列三个追加日志）。与 C73 同一条规矩：不补录
    # 不是报错，是**不进分母**。
    "internal/input/sampler",         # C74
    "internal/expertise/pkgrepo",    # C16
    "internal/expertise/rawexp",     # C13
    "internal/expertise/distiller",  # C14（5.2.1 归 L3，门限同为 80%）
    "internal/expertise/manager",    # C12（5.2.1 归 L3，门限同为 80%）
    "internal/expertise/evaluator",  # C15（5.2.1 归 L3，门限同为 80%）
    "internal/expertise/trigger",    # C17（5.2.1 归 L3，门限同为 80%）
    "internal/expertise/editor",     # C18（5.2.1 归 L3，门限同为 80%）
    "internal/execution/rulesetmgr",  # C27
    "internal/execution/ruleengine",  # C26（5.2.1 归 L3，门限同为 80%）
    "internal/execution/clamp",  # C28（5.2.1 归 L3，门限同为 80%）
    "internal/execution/template",  # C29（5.2.1 归 L3，门限同为 80%）
    "internal/ml/inference",       # C9
    "internal/ml/modelregistry",     # C7
    "internal/ml/modelsvcrouter",    # C8（5.2.1 归 L3，门限同为 80%）
    "internal/llm/contextmgr",       # C3
    "internal/llm/gateway",          # C1
    "internal/llm/router",           # C2
    "internal/llm/prompter",         # C4（5.2.1 归 L3，门限同为 80%）
    "internal/llm/parser",           # C5（5.2.1 归 L3，门限同为 80%）
    "internal/llm/safety",           # C6
    "internal/runtime/memory",       # C53
    "internal/runtime/agentruntime",  # C50（5.2.1 归 L4，门限同为 80%）
    "internal/runtime/toolregistry",  # C51（5.2.1 归 L4，门限同为 80%）
    "internal/runtime/triggersvc",    # C52（5.2.1 归 L4，门限同为 80%）
    "internal/runtime/skillsvc",      # C54（5.2.1 归 L4，门限同为 80%）
    "internal/execution/docchannel",  # C30
    "internal/execution/idempotency",  # C34
    "internal/execution/devicechannel",  # C32
    "internal/execution/humanchannel",  # C31
    "internal/execution/receipts",      # C35
    "internal/execution/softwarechannel",  # C33
    "internal/execution/dryrun",           # C59（5.2.1 归 L4，门限同为 80%）
    "internal/execution/configagent",      # C37（5.2.1 归 L4，门限同为 80%）
    "internal/interaction/notifysvc",         # C65（5.2.1 归 L4，门限同为 80%）
    "internal/interaction/creator",           # C46（5.2.1 归 L5，门限同为 80%）
    "internal/interaction/workbench",         # C47（5.2.1 归 L5，门限同为 80%）
    "internal/interaction/wizard",            # C49（5.2.1 归 L5，门限同为 80%）
    "internal/interaction/gateway",           # C48（5.2.1 归 L5，门限同为 80%）
    "internal/delivery/installer",            # C68（5.2.1 归 L5，门限同为 80%）
    "internal/delivery/assetport",            # C70（5.2.1 归 L5，门限同为 80%）
    "internal/delivery/agentmgr",             # C69（5.2.1 归 L5，门限同为 80%）
    "internal/delivery/userportal",           # C72（5.2.1 归 L5，门限同为 80%）
    "internal/delivery/adminconsole",         # C71（5.2.1 归 L5，门限同为 80%）
    # siteserver：不是组件（无契约卡），是三站点共用的 HTTP 传输层，
    # 身份注入与错误翻译若失真会直接击穿 C47/C71/C72 的安全判定，门禁同 80%。
    "internal/delivery/siteserver",
    # seed：不是组件，是部署投放的落点（工具条目 + 标准规则集）。它代行的是
    # 两个受治理入口（C51 注册、C27 起草→提交→审批），判错一次的后果是
    # "投放报告说成功、运行期说工具不存在"，门禁同 80%。
    "internal/delivery/seed",
]

# 平台层：不是组件，6.11.6 的「其余组件 ≥80%」严格说覆盖不到它。
#
# 但这一层错了同样没人拦得住：`preflight` 是 `aei doctor` 的判定内核，结论直接决定
# 「这套部署能不能启动」；`locator` 是全局来源定位结构，判错就等于「引用指向了别处」；
# `logx` 的 `TraceID` 是 C55 留痕与 C57 审计的串联依据。所以平台层**整层**守 80%。
#
# 更正（重要）：这里原先挂着一条 TODO，写着「logx 13% / locator 27% / scope 33%
# / ids 63% / retry 76%，暂不进分母，否则门禁第一天就是红的」。**那条记录早就过期了**——
# 那五包在后续批次里各自补了带断言的用例（每包 10—18 处），实测
# logx 94.5% / locator 100% / scope 100% / ids 98.2% / retry 97.4%，
# errors / canonical / metrics / health 也都在 80% 以上。于是整层纳入分母：
# 门禁从「不敢开」变成「开得起」。
#
# 教训写在这里而不是只写进文档：**欠账记录会和代码一起腐烂**。一条「当前覆盖率远低于
# 80%」的注释没人会去复核，一过期就变成一句「我们知道自己很差」的自我安慰，而实际上
# 早就不差了。改成断言（纳入分母）才有人替它保鲜。
PLATFORM = [
    "internal/platform/preflight",
    # 纳入：这五包原被那条过期的 TODO 挡在分母外。
    "internal/platform/logx",
    "internal/platform/locator",
    "internal/platform/scope",
    "internal/platform/ids",
    "internal/platform/retry",
    # 这四个本来就在 80% 以上，一起纳入同一道门——分档的用处是「哪里弱看哪里」，
    # 不是「把强的挑出来单列」。
    "internal/platform/errors",
    "internal/platform/canonical",
    "internal/platform/metrics",
    "internal/platform/health",
]

# 装配层：`internal/boot` 不是组件，6.11.6 的分层门限覆盖不到它。
#
# **这一档是补上门的，不是补数的。** 台账原话是「装配层没有行覆盖率
# 门禁」，证据是 L0L1 / L2 两个 scope 都不含 `internal/boot`。它是全仓改动最频繁的包
# 却一直挂在任何一道覆盖率门之外——等于「最容易坏的地方
# 没人看着」。
#
# 门限定 **75**，实测基线 **75.4%**。这个数不好看，所以要说清它是什么：它**只保证不下降**，不是「达标」。
# 装配层的难覆盖点集中在两类，都不是"补几条用例"能解决的：
#   - 失败分支要造"组件装好了但报错"，而装配层的失败面大多是 `if x == nil`
#     （未装配），这些反而是覆盖到的；真正难的是 `return nil, err` 的传播路径；
#   - 大量代码是**装配序列**本身（`wire*` 函数里连着二十个 `With...`），
#     测它要么起整机（已经起了）、要么逐行断言配置，后者是把装配抄一遍。
# 定 75 而不是 60：60 会让"这一版把一大块装配挪进新文件"这种改动悄悄通过。
# 拉高是后续版本的事，但**先有门**——与 `PLATFORM` 那段「欠账记录会腐烂」同一条理由。
#
# 快速路径（`--pkgs`）：`internal/boot` 除了两个 cmd 之外**没人 import**，
# 所以用全部 217 个插桩二进制去集它的块，等于用 45 分钟换 7 分钟能拿到的同一个数。
# 命令：`python scripts/cover.py --scope boot --pkgs ./internal/boot/ ./cmd/...`
BOOT = [
    "internal/boot",
]

SCOPES = {
    "l0l1": L0L1,
    "l2": L2,
    "platform": PLATFORM,
    # 装配层单列一档。
    "boot": BOOT,
    # all 只含组件层：平台层与装配层单独统计，避免改动既有基线口径。
    "all": L0L1 + L2,
}
DEFAULT_GATE = {"l0l1": 90.0, "l2": 80.0, "platform": 80.0, "boot": 75.0, "all": 85.0}

# 需要跳过：连接真实外部服务的实现（CI 上无常驻服务）。
# 当前为空——impl/s3 改用进程内 httptest 假服务测试（94.4%），
# 真实端点由 AEI_TEST_S3_ENDPOINT 环境变量另行驱动，不再需要豁免。
SKIP = ()

# 覆盖率轮廓与探针二进制的落点。默认仍在 build/cover，但允许用 AEI_COVER_DIR 改到项目外：
# 2026-11-07 实测——42MB 的 L2 插桩二进制放在 build/cover 下执行时会卡死在
# `argon2.initBlocks`（CPU 45 秒增量 0.11s，机器负载 2%，同二进制同一用例复制到
# %LOCALAPPDATA%\Temp 跑就 51.8s 通过）。项目目录上有文件监视/备份层，
# 与本文件里记过的 `_pkg_.a: Access is denied` 是同一层东西。
BUILD_DIR = os.environ.get("AEI_COVER_DIR") or os.path.join("build", "cover")


def go(*args: str) -> str:
    env = dict(os.environ)
    env.setdefault("GOPROXY", "https://goproxy.cn,direct")
    env.setdefault("CGO_ENABLED", "1")  # 同上：避免静态链接插桩二进制触发扫描死锁
    out = subprocess.run(["go", *args], capture_output=True, text=True, env=env)
    if out.returncode != 0:
        sys.stderr.write(out.stdout + out.stderr)
        raise SystemExit(f"go {' '.join(args)} 失败")
    return out.stdout


def packages() -> list[str]:
    """列出参与统计的包：全部测试包 + L0/L1 前缀展开出的真实包。"""
    seen: list[str] = []
    for p in go("list", "./internal/...", "./test/...").split():
        if not any(s in p for s in SKIP):
            seen.append(p)
    return seen


def cover_targets(scope: str = "l0l1") -> list[str]:
    """目录前缀不是包名——必须展开成真实包路径才能交给 -coverpkg。"""
    out: list[str] = []
    for prefix in SCOPES[scope]:
        for p in go("list", "./" + prefix + "/...").split():
            if not any(s in p for s in SKIP) and p not in out:
                out.append(p)
    return out


def run_profiles(pkgs: list[str], scope: str = "l0l1", resume: bool = False) -> list[str]:
    os.makedirs(BUILD_DIR, exist_ok=True)
    if not resume:
        for f in glob.glob(os.path.join(BUILD_DIR, "*.out")):
            os.remove(f)
    coverpkg = ",".join(cover_targets(scope))
    # 构建与执行分开（2026-11-03 环境教训）：本机拦截层会短暂占用刚创建的
    # 文件，`go test` 链接完 40MB 插桩二进制后立刻 exec，恰撞锁窗——
    # 二进制起来写完 mode 头就被掐掉，go 空等到包超时（boot 实测卡 33 分钟、
    # CPU 只走了 10 秒）。改成先 `-c` 落盘、隔几秒让扫描过去、再直接跑二进制；
    # 探针验证过这条链路（同一二进制延迟执行后 0.05s 通过并正常产 profile）。
    # 单包超时上限放宽到 45 分钟：这不是放低质量门槛，是本机文件 I/O 被
    # 拦截层拖慢时 internal/boot 这类重 I/O 包会超过默认 10 分钟包超时；
    # 判据仍是「通过与否」。
    exe = os.path.abspath(os.path.join(BUILD_DIR, "probe.exe"))
    files = []
    for i, p in enumerate(pkgs, 1):
        out = os.path.abspath(os.path.join(BUILD_DIR, f"p{i}.out"))
        if resume and os.path.exists(out):
            # --resume：上次跑批被环境掐死（如 Defender 锁死站点包构建）时，
            # 已有 profile 直接续用，只补没跑到的包。注意 profile 的插桩目标
            # 与 scope 绑定，跨 scope 复用会拿错块，--resume 仅限同 scope 续跑。
            files.append(out)
            print(f"[{i}/{len(pkgs)}] {p} 跳过（--resume 已有 profile）", flush=True)
            continue
        # 无测试包必须先拦下：`go test -c` 对它退出码是 0 但**不落二进制**，
        # 若沿用固定 exe 路径，下一步会误跑上一个包留下的二进制——
        # 在错误的 cwd 下轻则把别人的测试跑挂（masking/contract 实测如此），
        # 重则给并集塞进来路不明的块。无测试包对并集贡献零块，
        # 如实写一份只有 mode 头的空 profile。
        if go("list", "-f", "{{len .TestGoFiles}}/{{len .XTestGoFiles}}", p).strip() == "0/0":
            with open(out, "w", encoding="utf-8") as fh:
                fh.write("mode: atomic\n")
            files.append(out)
            print(f"[{i}/{len(pkgs)}] {p} OK（无测试文件）")
            continue
        # 不许 os.remove(exe)：固定路径每轮一删会撞沙箱的批量删除闸
        # （SAFE_DELETE_BULK_CONFIRM_REQUIRED，实测第 75 轮把整个跑批掐死）。
        # `go test -c -o` 本身就覆盖写目标文件，不需要先删。
        # 构建步也要重试（2026-11-04 环境教训）：拦截层不只在执行时占文件，
        # 链接刚落盘的 .a / .exe 同样会被短暂锁住（boot.test.exe、_pkg_.a 实测
        # 都撞过 Access is denied）。构建失败与「覆盖率不达标」是两回事，
        # 前者重试，后者照旧判死。
        # 2026-11-04 深夜实测：Defender（MsMpEng）扫插桩大档超过 40s 窗口，
        # (0,10,30) 三趟全撞死在 siteserver => 窗口拉长到约 4 分钟。
        built = False
        delays = (0, 15, 30, 60, 120)
        for attempt, delay in enumerate(delays, 1):
            if delay:
                time.sleep(delay)
            env_b = dict(os.environ)
            env_b.setdefault("GOPROXY", "https://goproxy.cn,direct")
            env_b.setdefault("CGO_ENABLED", "1")  # 2026-11-05：CGO=0 静态链接的插桩大二进制
        # 触发 Defender 深度扫描死锁（go 阻塞在文件 I/O，CPU 分钟级不走，实测三次）；
        # CGO=1 走 pie，同样撞扫描但快速失败可重试。纯 Go 项目无 cgo 依赖，pie 可内部链接。
            rb = subprocess.run(
                ["go", "test", "-c", "-o", exe, "-covermode=atomic",
                 "-coverpkg=" + coverpkg, p],
                capture_output=True, text=True, env=env_b)
            if rb.returncode == 0:
                built = True
                break
            sys.stderr.write(
                f"{p}：第 {attempt} 次构建失败（rc={rb.returncode}），"
                f"{'重试' if attempt < len(delays) else '放弃'}\n")
            sys.stderr.write((rb.stdout or "")[-1500:] + (rb.stderr or "")[-1500:])
        if not built:
            raise SystemExit(f"覆盖率探针构建失败：{p}")
        if not os.path.exists(exe):
            raise SystemExit(f"{p}：go test -c 退出码为 0 却没有产出二进制")
        pkgdir = go("list", "-f", "{{.Dir}}", p).strip()
        env = dict(os.environ)
        env.setdefault("GOPROXY", "https://goproxy.cn,direct")
        env.setdefault("CGO_ENABLED", "1")  # 同上：避免静态链接插桩二进制触发扫描死锁
        # 成败只看退出码：测试框架只在 profile 完整写完后才以 0 退出；
        # 二进制被拦截层掐掉时 rc 非 0 或超时。profile 只剩 mode 头是
        # 合法形态——该包的测试二进制没链入任何 coverpkg 包（如 platform 层
        # 对 l0l1 作用域），并集口径下它本来就贡献零块。
        ok = False
        for attempt, delay in enumerate((3, 20), 1):
            time.sleep(delay)
            try:
                r = subprocess.run(
                    [exe, "-test.count=1", "-test.timeout=45m",
                     "-test.coverprofile=" + out],
                    cwd=pkgdir, env=env, capture_output=True, text=True,
                    timeout=50 * 60)
            except subprocess.TimeoutExpired:
                sys.stderr.write(f"{p}：第 {attempt} 次执行超时（50m）\n")
                continue
            if r.returncode == 0:
                ok = True
                break
            sys.stderr.write(
                f"{p}：第 {attempt} 次执行失败（rc={r.returncode}），"
                f"{'重试' if attempt == 1 else '放弃'}\n")
            sys.stderr.write(r.stdout[-2000:] + r.stderr[-2000:])
        if not ok:
            raise SystemExit(f"覆盖率执行失败：{p}")
        files.append(out)
        print(f"[{i}/{len(pkgs)}] {p} OK")
    return files


def merge(files: list[str]) -> dict[str, tuple[int, int]]:
    """按块取并集：同一块取各 profile 中的最大命中次数。"""
    blocks: dict[str, tuple[int, int]] = {}
    for f in files:
        with open(f, encoding="utf-8") as fh:
            for line in fh:
                line = line.strip()
                if not line or line.startswith("mode:"):
                    continue
                loc, ns, cnt = line.rsplit(" ", 2)
                n, c = int(ns), int(cnt)
                if loc in blocks:
                    blocks[loc] = (n, max(blocks[loc][1], c))
                else:
                    blocks[loc] = (n, c)
    return blocks


def pkg_of(path: str) -> str:
    """把一条 profile 位置归一成**目录**；分组留给下面的 scope 前缀求和。

    这里有一处修正：原来取「前三段」，隐含假设是「组件目录恒为两段」
    （`internal/<层>/<组件>`）。装配层 `internal/boot` 只有两段，取前三段就取到了
    **文件名**，于是逐包那行恒显示 0（而合计是对的——它走 `ALL`，不经过这里）。
    一个显示 0% 却在合计里贡献 75% 的表，比没有表更容易让人误判。

    改成「去掉文件名、保留整条目录」，再由 `scope_totals` 按 scope 前缀求和：
    组件目录里再嵌几层（`internal/boot/sub/x.go`）也不会漏。
    """
    p = path.replace("\\", "/")
    i = p.find("internal/")
    if i < 0:
        return p
    return p[i:].rsplit("/", 1)[0] if "/" in p[i:] else p[i:]


def scope_totals(agg: dict[str, list[int]], prefixes: list[str]) -> dict[str, list[int]]:
    """按 scope 前缀把目录级块并成「一组件一行」。

    前缀而不是等号：`internal/boot` 与 `internal/boot/sub` 都算它，否则一次
    「把装配拆进子目录」的重构会让覆盖率凭空掉一半。
    """
    out: dict[str, list[int]] = {}
    for k in prefixes:
        total = covered = 0
        for key, (n, c) in agg.items():
            if key == k or key.startswith(k + "/"):
                total += n
                covered += c
        out[k] = [total, covered]
    return out


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--scope", choices=sorted(SCOPES), default="l0l1",
                    help="统计范围：l0l1（默认，6.11.6 基线 90%%）/ l2（80%%）/ "
                         "platform（80%%）/ boot（75%%，装配层）/ all")
    ap.add_argument("--gate", type=float, default=None, help="低于该百分比则退出码非 0")
    ap.add_argument("--reuse", action="store_true", help="复用已有 profile，不重跑测试")
    ap.add_argument("--resume", action="store_true", help="同 scope 断点续跑：不清空、跳过已有 profile")
    # 限定实际要跑的测试包。
    #
    # 缺省行为一个字没变（跑全部测试包）；这一位是给「目标包只有它自己的测试能碰到」
    # 的情形（目前只有装配层 `internal/boot`）留的快速路径。**它只减少跑批范围，
    # 不改变 `-coverpkg`**：插桩目标仍由 `--scope` 决定，所以并集口径不变。
    # 用错这一位（把真正覆盖目标的包漏掉）会让覆盖率虚高——所以只在
    # 「目标包不被任何其他包 import」时才用它，判据是 `go list -deps`。
    ap.add_argument("--pkgs", nargs="+", default=None,
                    help="只跑这些测试包（缺省：全部；仅用于目标包无外部消费者的作用域）")
    args = ap.parse_args()
    gate = args.gate if args.gate is not None else DEFAULT_GATE[args.scope]

    if args.reuse:
        files = sorted(glob.glob(os.path.join(BUILD_DIR, "*.out")))
    else:
        files = run_profiles(args.pkgs or packages(), args.scope, resume=args.resume)
    blocks = merge(files)

    agg: dict[str, list[int]] = defaultdict(lambda: [0, 0])
    for loc, (n, c) in blocks.items():
        key = pkg_of(loc.split(":")[0])
        agg[key][0] += n
        agg["ALL"][0] += n
        if c > 0:
            agg[key][1] += n
            agg["ALL"][1] += n

    rows = []
    for k, (total, cov) in scope_totals(agg, SCOPES[args.scope]).items():
        rows.append((k, total, cov, 100.0 * cov / total if total else 0.0))
    rows.sort(key=lambda r: r[3])

    label = {
        "l0l1": "L0 + L1 合计",
        "l2": "L2 合计",
        "platform": "平台层合计",
        "boot": "装配层合计",
        "all": "L0 + L1 + L2 合计",
    }[args.scope]
    w = max([len(r[0]) for r in rows] + [len(label)])
    print(f"scope: {args.scope}   基线: {gate:.0f}%")
    print(f"{'package'.ljust(w)}  stmts  covered      %")
    for k, total, cov, pct in rows:
        flag = "" if pct >= gate else f"  <- 低于 {gate:.0f}% 基线"
        print(f"{k.ljust(w)}  {total:5d}   {cov:5d}   {pct:5.1f}{flag}")
    total, cov = agg["ALL"]
    pct = 100.0 * cov / total if total else 0.0
    print("-" * (w + 24))
    print(f"{label.ljust(w)}  {total:5d}   {cov:5d}   {pct:5.1f}")

    with open(os.path.join(BUILD_DIR, "union.out"), "w", encoding="utf-8") as fh:
        fh.write("mode: atomic\n")
        for loc, (n, c) in blocks.items():
            fh.write(f"{loc} {n} {c}\n")

    if gate and pct < gate:
        print(f"\n门禁未通过：{pct:.1f}% < {gate:.1f}%（6.11.6 质量基线）")
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
