#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""按平台出「一键安装包」（Windows / Linux / macOS × amd64 / arm64）。

产出目录结构（解压后即是这一层）：

    aei-<ver>-<os>-<arch>/
      bin/aei[.exe]
      migrations/sqlite/*.sql
      migrations/postgres/*.sql
      install.sh             （Linux / macOS）
      install.ps1 install.cmd（Windows）
      INSTALL.md
      LICENSE

为什么要把 `migrations/` 和可执行文件一起发：`aei init` 要建库，
建库靠迁移脚本。少了它 `aei init` 会失败（不再静默成功），
所以安装包里它是**必要文件**，不是可选文档。

**两个方言都要发**：`aei init` 按实际连接的库选目录，
配了 `AEI_PG_DSN` 就找 `migrations/postgres`。只发 sqlite 那一份，
在 PostgreSQL 形态下会撞「迁移目录里没有脚本」——装不上，且措辞指向
一个看起来正确的目录。

用法：
    python scripts/package.py --version 2.23.0
    python scripts/package.py --version 2.23.0 --targets linux/amd64,windows/amd64
"""
from __future__ import print_function

# 交付包里必须带齐的迁移方言目录。
MIGRATION_DIALECTS = ("sqlite", "postgres")

import argparse
import hashlib
import os
import shutil
import subprocess
import sys
import tarfile
import time
import zipfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

ALL_TARGETS = [
    ("windows", "amd64"),
    ("windows", "arm64"),
    ("linux", "amd64"),
    ("linux", "arm64"),
    ("darwin", "amd64"),
    ("darwin", "arm64"),
]

INSTALL_MD = """# AEI Framework {ver}（{os}/{arch}）

## 一键安装

{one_liner}

安装脚本做四件事：铺文件 → `aei init`（建库、建管理员、写服务定义）→
装载服务 → 等 `/api/health` 通过。**健康检查不通过不会报成功。**

安装后：

| 项 | 位置 |
| --- | --- |
| 安装目录 | {prefix} |
| 数据目录 | {data_dir} |
| 健康检查 | http://127.0.0.1:{port}/api/health |

## 手动安装（不想用脚本时）

```
./bin/aei init --data-dir <数据目录> --port 8080
./bin/aei serve --data-dir <数据目录>
```

`migrations/` 必须与 `bin/` 同级——`aei init` 靠它建库，缺了会直接失败。

## 常用命令

```
aei doctor  --data-dir <数据目录>    # 逐组件三态自检
aei upgrade --data-dir <数据目录>    # 升级（失败自动回滚）
aei uninstall --data-dir <数据目录>  # 卸载（--purge-data 连数据一起清）
```

## 标准规则集与工具投放（装完必须跑一次）

标准模板（standard-report 等）不需要投放：serve 启动时会自动补齐。
**规则集与工具**是受治理产物——谁起草、谁审批必须有人署名，因此装好后
由运维显式执行（`seed/` 已随包解压到安装目录）：

**先备两个管理员**。起草人与审批人必须都持有 IAM 的 `tenant_admin`，且不能
是同一人：

```
aei admin --username <账号> --data-dir <数据目录>   # 第二个管理员（不存在则建）
```

- 第一个管理员由 `aei init` 建出（安装脚本会打印一次性口令）；
- 第二个用 `aei admin` 建；账号已存在时只补授 `tenant_admin`，不重置口令；
- **门户「注册」产出的是 operator，不能审批规则集**。注册完直接投会停在
  `RSM-403-001`（IAM-403-002 未授权，rc=2），随后创建 Agent 会以
  `CRE-422-013`「缺 ruleset 生效版本」失败——看起来像产品缺陷，实际是少了
  这一步。

然后投放：

```
aei seed --data-dir <数据目录> --dir <安装目录>/seed --drafter <起草人> --approver <审批人>
```

重复执行是安全的：已在位且内容一致的条目会自动跳过。

投放后用 `aei doctor` 复核「标准规则集（C27）」一项，应显示 `生效 5/5`。
显示「生效 0/5」就是上面的管理员步骤没做全。

## 可选资产（放了就换真，不放照常跑）

单机形态自带一批开发态替身：链路跑得通，但输出不是真做的。下面四个入口
**放进对应位置、重启即生效**；`aei doctor` 会逐处说「还剩几处替身」以及每处的后果与替换点。

| 放什么 | 位置（相对数据目录） | 换了什么 |
| --- | --- | --- |
| 模型端点 | `config/models.json` | C1 的 `dev-*` 厂商退出；登记 `kind` 为 `embedding` 的模型后，C41 的 hash 向量换成真语义向量 |
| 分词词表 | `tokenizers/tokenizer.json` | C3 的「字符数 / 4」估算换成真 BPE 分词数（`model.type` 必须为 `BPE`，且 `vocab` 与 `merges` 缺一不可） |
| 技能端点 | `config/skills.json` | C54 的形态回执换成真 HTTP 调用 |
| 本地经验包 | `packages/`（可递归） | C16 有了只读来源；与系统包同名的本地包**不可见**（不是"本地优先"） |

技能端点的最小形状（键是 C51 里注册的技能标识）：

```json
{{"skills": {{"pdf.parse": {{"url": "http://skills.internal:9001/invoke"}}}}}}
```

三条纪律，都是为了不出现「配了不生效」：

- **文件在就必须能用**：三个配置读不懂、字段不合规一律**启动失败并点名文件**，
  不会静默退回替身或估算——一份写错的配置安静生效，比没配更难查。
- **技能端点是"全真"而不是"部分降级"**：`skills.json` 一旦存在，未登记的 entry
  一律以 `SKL-503-004` 拒绝，**不回退内置替身**。混装时「这次是真做的还是编的」
  只能靠翻响应里的 `mock` 键判断，一个需要猜字段才能判断真伪的出口，比全假更危险。
- **改完用 `aei doctor` 复核**：替身那一行说「几处」并逐处给替换点；本地包那一行
  说加载了几个、跳过了哪些、为什么跳过。

演练用的演示数据默认关闭：`AEI_DEV_DEMO=1` 会播种三张假订单与两台假设备
（只为把链路走通，**不要在生产打开**）。
"""


def run(cmd, env=None):
    p = subprocess.Popen(cmd, cwd=ROOT, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, env=env)
    out, _ = p.communicate()
    return p.returncode, (out or b"").decode("utf-8", "replace")


def build(target, out_dir, version):
    goos, goarch = target
    exe = "aei.exe" if goos == "windows" else "aei"
    dst = os.path.join(out_dir, "bin", exe)
    if not os.path.isdir(os.path.dirname(dst)):
        os.makedirs(os.path.dirname(dst))
    env = dict(os.environ)
    env["GOOS"] = goos
    env["GOARCH"] = goarch
    env["CGO_ENABLED"] = "0"
    cmd = [
        "go", "build", "-trimpath",
        # 两个注入点：main.Version（`aei version`）与 boot.instVersion（安装台账）。
        # 只注一个的结果是台账记旧版而二进制报新版——「装的是哪一版」
        # 从此只能靠猜。
        "-ldflags", "-s -w -X main.Version=%s -X github.com/aei/aei/internal/boot.instVersion=%s" % (version, version),
        "-o", dst, "./cmd/aei",
    ]
    rc, out = run(cmd, env)
    return rc, out, dst


def stage(version, goos, goarch, binary):
    name = "aei-%s-%s-%s" % (version, goos, goarch)
    # 暂存目录放在 `.stage/` 下而不是 `dist/` 根：`dist/` 是交付目录，只放
    # 归档与校验清单；而暂存目录**从不删除**——`stage` 是幂等的（建目录 +
    # 逐文件覆盖），删它只会惹麻烦。
    out_dir = os.path.join(ROOT, "build", "dist", ".stage", name)
    # 一律「建目录 + 逐文件覆盖」而不是「先删再复制」：本机删除会走回收站，
    # 回收站一旦失败，后面就会撞「目标已存在」。覆盖写不需要删除权限。
    os.makedirs(os.path.join(out_dir, "bin"), exist_ok=True)
    shutil.copy2(binary, os.path.join(out_dir, "bin", os.path.basename(binary)))

    for dialect in MIGRATION_DIALECTS:
        mig_src = os.path.join(ROOT, "migrations", dialect)
        mig_dst = os.path.join(out_dir, "migrations", dialect)
        os.makedirs(mig_dst, exist_ok=True)
        for fn in sorted(os.listdir(mig_src)):
            shutil.copy2(os.path.join(mig_src, fn), os.path.join(mig_dst, fn))

    if goos == "windows":
        for f in ("install.ps1", "install.cmd"):
            shutil.copy2(os.path.join(ROOT, "deploy", "installer", f), os.path.join(out_dir, f))
        one_liner = "双击 install.cmd，或：\n\n    powershell -ExecutionPolicy Bypass -File install.ps1"
        prefix, data_dir = r"%LOCALAPPDATA%\AEI", r"%LOCALAPPDATA%\AEI\var\lib\aei"
    else:
        shutil.copy2(os.path.join(ROOT, "deploy", "installer", "install.sh"), os.path.join(out_dir, "install.sh"))
        os.chmod(os.path.join(out_dir, "install.sh"), 0o755)
        if goos == "darwin":
            one_liner = "    cd 解压后的目录 && ./install.sh      # 想装到系统目录时用 sudo ./install.sh"
            prefix, data_dir = "/usr/local/aei", "/usr/local/aei/var/lib/aei"
        else:
            one_liner = "    cd 解压后的目录 && sudo ./install.sh"
            prefix, data_dir = "/opt/aei", "/opt/aei/var/lib/aei"

    lic = os.path.join(ROOT, "LICENSE")
    if os.path.isfile(lic):
        shutil.copy2(lic, os.path.join(out_dir, "LICENSE"))

    # 投放清单跟包走：规则集与工具是受治理产物，
    # 由运维在装好的机器上显式执行 `aei seed --dir <prefix>/seed` 投放
    # （谁起草、谁审批）。标准模板不需要清单在盘上——它内嵌进二进制、
    # serve 启动时幂等自投放（internal/delivery/seed/standard）。
    seed_src = os.path.join(ROOT, "deploy", "seed")
    seed_dst = os.path.join(out_dir, "seed")
    os.makedirs(seed_dst, exist_ok=True)
    for fn in sorted(os.listdir(seed_src)):
        if fn.endswith(".json"):
            shutil.copy2(os.path.join(seed_src, fn), os.path.join(seed_dst, fn))

    with open(os.path.join(out_dir, "INSTALL.md"), "w", encoding="utf-8", newline="\n") as f:
        f.write(INSTALL_MD.format(
            ver=version, os=goos, arch=goarch, one_liner=one_liner,
            prefix=prefix, data_dir=data_dir, port=8080,
        ))
    verify_installers()
    verify_staged(goos, out_dir)
    return name, out_dir


BOM = b"\xef\xbb\xbf"


def verify_installers():
    """安装脚本必须铺设**双方言迁移与投放清单**，打包当下就判。

    #8 的事故形状：包里带了 sqlite + postgres 两份迁移（verify_staged 也查了），
    而 install.sh / install.ps1 的「前置检查 + 铺设」只点名 sqlite——装完配
    AEI_PG_DSN 切 PostgreSQL 的机器在 `aei init` / `aei upgrade` 那一步才炸。

    #11 的事故形状：包里不带 seed/、安装脚本不铺它，装好的机器上想投
    标准规则集与工具（`aei seed --dir <prefix>/seed`）只能回安装包里翻——
    而安装包在现场通常早就删了。

    判据是文本锚点：谁把安装脚本改回「只铺 sqlite」或「不铺 seed」，
    打包这一步就红——不等装机现场来发现。
    """
    sh = os.path.join(ROOT, "deploy", "installer", "install.sh")
    ps1 = os.path.join(ROOT, "deploy", "installer", "install.ps1")
    for path in (sh, ps1):
        with open(path, "rb") as f:
            text = f.read().decode("utf-8-sig", "replace")
        dia = text.count("migrations/postgres") + text.count("migrations\\postgres")
        dia += text.count("migrations/$d") + text.count("migrations\\$d")
        if dia < 4:
            raise SystemExit(
                "打包失败：%s 没有铺设双方言迁移（postgres 命中 %d 处，需 ≥4："
                "前置检查 + 铺设循环）——对账 #8" % (os.path.basename(path), dia))
        # seed 锚点按脚本各自的路径写法定：sh 用 /seed，ps1 用 Join-Path "seed"。
        if os.path.basename(path) == "install.sh":
            seed = text.count("/seed")
        else:
            seed = text.count('"seed"') + text.count("\\seed")
        if seed < 2:
            raise SystemExit(
                "打包失败：%s 没有铺设投放清单 seed/（seed 命中 %d 处，需 ≥2："
                "前置检查 + 铺设循环）——对账 #11" % (os.path.basename(path), seed))


def verify_staged(goos, out_dir):
    """打包当下就判：包里的脚本与迁移脚本必须与仓库里的**逐字节一致**。

    这条断言的理由是「打包跑在定稿之前」这个具体事故：发行包里的 install.ps1
    比仓库里那份少了两千多字节，而「解压即装」的验收是在旧脚本上做的。
    没有这条断言，包的年龄只能靠 mtime 猜——copy2 连 mtime 都给它保下来了。
    """
    pairs = [("migrations/" + d, "migrations/" + d) for d in MIGRATION_DIALECTS]
    pairs += [("deploy/seed", "seed")]  # 投放清单
    if goos == "windows":
        pairs += [("deploy/installer/install.ps1", "install.ps1"),
                  ("deploy/installer/install.cmd", "install.cmd")]
    else:
        pairs += [("deploy/installer/install.sh", "install.sh")]
    if os.path.isfile(os.path.join(ROOT, "LICENSE")):
        pairs.append(("LICENSE", "LICENSE"))

    for rel_src, rel_out in pairs:
        s = os.path.join(ROOT, rel_src)
        o = os.path.join(out_dir, rel_out)
        if os.path.isdir(s):
            for fn in sorted(os.listdir(s)):
                if sha256(os.path.join(s, fn)) != sha256(os.path.join(o, fn)):
                    raise SystemExit("打包失败：%s 与仓库里的 %s 不一致" % (os.path.join(rel_out, fn), os.path.join(rel_src, fn)))
            continue
        if sha256(s) != sha256(o):
            raise SystemExit("打包失败：%s 与仓库里的 %s 不一致（包内是旧版本？）" % (rel_out, rel_src))

    if goos == "windows":
        ps1 = os.path.join(out_dir, "install.ps1")
        with open(ps1, "rb") as f:
            head = f.read(3)
        if head != BOM:
            raise SystemExit("打包失败：install.ps1 缺 UTF-8 BOM——PS 5.1 会按 ANSI 读，中文注释会啃掉引号")
        cmd = os.path.join(out_dir, "install.cmd")
        with open(cmd, "rb") as f:
            raw = f.read()
        try:
            raw.decode("ascii")
        except UnicodeDecodeError:
            raise SystemExit("打包失败：install.cmd 不是纯 ASCII——.cmd 按 OEM 代码页读，会破坏批处理解析")


# 解压之后能不能直接跑，取决于**归档里记的权限位**，不取决于打包机上的权限。
# Windows 的 `os.chmod` 只切只读位，`stat` 一律报 0666——`tarfile.add` 会把这个 0666
# 原样写进 tar 头，于是 Linux / macOS 上 `tar xzf` 出来的 `install.sh` 是 0666，
# 文档教用户跑的 `./install.sh` 当场 Permission denied。
# 归档因此不再「照抄 stat」，而是按文件的角色显式定权限。
EXEC_FILES = ("bin/aei", "bin/aei.exe", "install.sh")
FILE_MODE = 0o644
EXEC_MODE = 0o755
DIR_MODE = 0o755


def _mode_of(rel):
    return EXEC_MODE if rel in EXEC_FILES else FILE_MODE


def _walk_rel(out_dir):
    """按归档内的相对路径列出目录与文件（顺序固定，便于比对）。"""
    dirs, files = [], []
    for base, _, names in os.walk(out_dir):
        rel_base = os.path.relpath(base, out_dir).replace("\\", "/")
        if rel_base != ".":
            dirs.append(rel_base)
        for fn in names:
            files.append(fn if rel_base == "." else rel_base + "/" + fn)
    return sorted(dirs), sorted(files)


def archive(name, out_dir, goos):
    dirs, files = _walk_rel(out_dir)
    if goos == "windows":
        path = os.path.join(ROOT, "build", "dist", name + ".zip")
        with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as z:
            for rel in files:
                full = os.path.join(out_dir, rel.replace("/", os.sep))
                with open(full, "rb") as f:
                    data = f.read()
                zi = zipfile.ZipInfo(name + "/" + rel, date_time=time.localtime(os.path.getmtime(full))[:6])
                zi.external_attr = _mode_of(rel) << 16
                zi.compress_type = zipfile.ZIP_DEFLATED
                z.writestr(zi, data)
        verify_archive(path, name, out_dir, goos)
        return path
    path = os.path.join(ROOT, "build", "dist", name + ".tar.gz")
    with tarfile.open(path, "w:gz") as t:
        for rel in [""] + dirs:
            ti = tarfile.TarInfo(name if rel == "" else name + "/" + rel)
            ti.type = tarfile.DIRTYPE
            ti.mode = DIR_MODE
            ti.mtime = int(os.path.getmtime(os.path.join(out_dir, rel.replace("/", os.sep))))
            t.addfile(ti)
        for rel in files:
            full = os.path.join(out_dir, rel.replace("/", os.sep))
            ti = tarfile.TarInfo(name + "/" + rel)
            ti.size = os.path.getsize(full)
            ti.mode = _mode_of(rel)
            ti.mtime = int(os.path.getmtime(full))
            with open(full, "rb") as f:
                t.addfile(ti, f)
    verify_archive(path, name, out_dir, goos)
    return path


def verify_archive(path, name, out_dir, goos):
    """包做出来了再判一遍：**归档里的就是暂存目录里的，且权限位对**。

    原有的三条断言比的是「暂存目录 vs 仓库」，没人比「归档 vs 暂存目录」——
    于是 tar 头里那串 0666 一路没人管，装的人解压出来跑不起来。
    这里补三条：文件集合一致、逐字节一致、可执行位一致。
    """
    _, files = _walk_rel(out_dir)
    want = {}
    for rel in files:
        with open(os.path.join(out_dir, rel.replace("/", os.sep)), "rb") as f:
            want[rel] = f.read()
    if goos == "windows":
        with zipfile.ZipFile(path) as z:
            got = sorted(i.filename for i in z.infolist() if not i.is_dir())
            exp = sorted(name + "/" + r for r in files)
            assert got == exp, "zip 文件集合与暂存目录不一致：%r != %r" % (got, exp)
            for rel in files:
                assert z.read(name + "/" + rel) == want[rel], "zip 内 %s 与暂存目录不一致" % rel
        return
    with tarfile.open(path) as t:
        members = dict((m.name[len(name) + 1:], m) for m in t.getmembers() if m.isfile())
        assert sorted(members) == files, "tar 文件集合与暂存目录不一致：%r != %r" % (sorted(members), files)
        for rel in files:
            m = members[rel]
            assert m.mode == _mode_of(rel), (
                "%s 的权限位是 %04o，应为 %04o——解压后跑不起来" % (rel, m.mode, _mode_of(rel)))
            assert t.extractfile(m).read() == want[rel], "tar 内 %s 与暂存目录不一致" % rel


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def write_manifest():
    """把 dist 里实际存在的安装包重算一遍 SHA-256，落成 sha256sum 格式的清单。

    依据是「磁盘上有什么」而不是「这次构建了什么」：`--targets` 只重建一部分时，
    清单仍然覆盖全部产物；缺失的目标直接不出现在清单里，不补空行。
    """
    dist = os.path.join(ROOT, "build", "dist")
    if not os.path.isdir(dist):
        return ""
    names = sorted(n for n in os.listdir(dist) if n.endswith(".tar.gz") or n.endswith(".zip"))
    if not names:
        return ""
    lines = []
    for n in names:
        lines.append("%s  %s" % (sha256(os.path.join(dist, n)), n))
    path = os.path.join(dist, "SHA256SUMS.txt")
    with open(path, "w", encoding="ascii", newline="\n") as f:
        f.write("\n".join(lines) + "\n")
    return path


def sign_manifest(key_path):
    """给校验清单追加 detached 签名（构建期动作，6.9.7）。

    用 `cmd/aesign`（Ed25519）签 `SHA256SUMS.txt`，产出两份随发布物走：
      - SHA256SUMS.txt.sig    签名值（base64）
      - SHA256SUMS.txt.keyref 公钥引用（ed25519:<hex>）——验签方拿它当信任根

    密钥本身永远不进仓库：`--sign-key` 指向构建环境自己的 keygen 产物
    （`aesign keygen --out <仓库外目录>`）。没给 key 就是不签——
    打包照常完成，如实说「未签名」，不伪造一份看起来像签过的东西。
    """
    dist = os.path.join(ROOT, "build", "dist")
    manifest = os.path.join(dist, "SHA256SUMS.txt")
    if not os.path.isfile(manifest):
        print("签名跳过：没有校验清单")
        return None
    env = dict(os.environ)
    proc = subprocess.run(
        ["go", "run", "./cmd/aesign", "sign", "--key", key_path, "--file", manifest],
        cwd=ROOT, env=env, capture_output=True)
    if proc.returncode != 0:
        # 签名失败必须中断：带一半签名的发布物会让验签方拿到
        # 一个「keyref 在、签名不在」的坏形态，比不签更糟
        out = proc.stdout.decode("utf-8", "replace")
        err = proc.stderr.decode("utf-8", "replace")
        print(out.strip())
        print(err.strip())
        raise SystemExit("aesign sign 失败（退出码 %d）——发布物未签名，已停止" % proc.returncode)
    text = proc.stdout.decode("utf-8", "replace")
    keyref = ""
    for line in text.splitlines():
        if line.startswith("公钥引用："):
            keyref = line.split("：", 1)[1].strip()
    if not keyref.startswith("ed25519:"):
        raise SystemExit("aesign 未给出可识别的公钥引用，实得输出：%r" % text)
    with open(manifest + ".keyref", "w", encoding="ascii", newline="\n") as f:
        f.write(keyref + "\n")
    print("签名：%s" % os.path.basename(manifest + ".sig"))
    print("公钥引用：%s（%s）" % (keyref, os.path.basename(manifest + ".keyref")))
    return manifest + ".sig"


def verify_manifest_signature(pub_path):
    """验发布物的 detached 签名（发版验收用，rv 脚本可独立调用）。

    dist 里同时存在 .sig 与 .keyref 才验；只有一份就是坏形态，必须报错。
    """
    dist = os.path.join(ROOT, "build", "dist")
    manifest = os.path.join(dist, "SHA256SUMS.txt")
    sig = manifest + ".sig"
    keyref_path = manifest + ".keyref"
    have_sig = os.path.isfile(sig)
    have_ref = os.path.isfile(keyref_path)
    if not have_sig and not have_ref:
        return False  # 未签名形态，交给调用方决定是否放行
    if have_sig != have_ref:
        raise SystemExit("坏形态：签名与公钥引用必须成对（.sig=%s, .keyref=%s）" % (have_sig, have_ref))
    if not os.path.isfile(pub_path):
        raise SystemExit("公钥文件不存在：%s" % pub_path)
    proc = subprocess.run(
        ["go", "run", "./cmd/aesign", "verify", "--pub", pub_path, "--sig", sig, "--file", manifest],
        cwd=ROOT, capture_output=True)
    if proc.returncode != 0:
        print(proc.stdout.decode("utf-8", "replace").strip())
        print(proc.stderr.decode("utf-8", "replace").strip())
        raise SystemExit("签名校验未通过")
    keyref = open(keyref_path, "r", encoding="ascii").read().strip()
    pub_hex = open(pub_path, "r", encoding="ascii").read().strip()
    import binascii
    if keyref != "ed25519:" + pub_hex:
        raise SystemExit("keyref 与公钥文件不是同一把钥匙（%s != %s）" % (keyref, "ed25519:" + pub_hex))
    print("签名校验通过（与 keyref 同钥）")
    return True


def main():
    ap = argparse.ArgumentParser(description="构建 AEI 各平台一键安装包")
    ap.add_argument("--version", default="dev", help="版本号（写进 aei version 与包名）")
    ap.add_argument("--targets", default="", help="逗号分隔的 os/arch，默认全部六个")
    ap.add_argument("--sign-key", default="", dest="sign_key",
                    help="私钥文件（aesign keygen 产物，须在仓库外）；给了才对 SHA256SUMS.txt 追加 detached 签名")
    args = ap.parse_args()

    targets = ALL_TARGETS
    if args.targets.strip():
        targets = []
        for item in args.targets.split(","):
            goos, _, goarch = item.strip().partition("/")
            if not goos or not goarch:
                print("目标格式应为 os/arch：%s" % item)
                return 2
            targets.append((goos, goarch))

    os.makedirs(os.path.join(ROOT, "build", "dist"), exist_ok=True)
    rows, failed = [], []
    for goos, goarch in targets:
        label = "%s/%s" % (goos, goarch)
        print("==> 构建 %s" % label)
        stage_root = os.path.join(ROOT, "build", "dist", ".stage", "%s-%s" % (goos, goarch))
        rc, out, binary = build((goos, goarch), stage_root, args.version)
        if rc != 0:
            print(out.strip())
            failed.append((label, out.strip().splitlines()[-1] if out.strip() else "构建失败"))
            continue
        name, out_dir = stage(args.version, goos, goarch, binary)
        path = archive(name, out_dir, goos)
        rows.append((label, os.path.basename(path), os.path.getsize(path), sha256(path)))
        # 不清理：`stage` 幂等覆盖已就位，而删除操作在本机被守卫拦下会
        # fail-closed 终止进程——把刚打好的包一起带走。
        # 暂存目录都在 `.stage/` 下，不污染交付目录。

    print("")
    print("%-16s %-34s %10s  %s" % ("目标", "产物", "字节", "sha256"))
    for label, fn, size, digest in rows:
        print("%-16s %-34s %10d  %s" % (label, fn, size, digest))
    manifest = write_manifest()
    if manifest:
        print("")
        print("校验清单：%s" % manifest)
        if args.sign_key.strip():
            sign_manifest(args.sign_key.strip())
        else:
            print("未签名（构建环境未提供 --sign-key）：如需签名，用 aesign keygen 生成密钥后重跑")
    if failed:
        print("")
        print("以下目标构建失败（**没有产物**）：")
        for label, why in failed:
            print("  %-14s %s" % (label, why))
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
