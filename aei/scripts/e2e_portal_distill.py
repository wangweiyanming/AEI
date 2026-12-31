# -*- coding: utf-8 -*-
"""C72 交付面「录入 → 自动萃取 → 查草稿 → 确认固化」端到端自验。

用法（先起一个干净的单机服务，数据目录与 SQLite 都指向可丢弃路径）：

    aei serve --addr 127.0.0.1:8082 --data-dir build/e2e_var --sqlite build/e2e_var/aei.db &
    python scripts/e2e_portal_distill.py [base_url]

为什么要这个脚本：契约测试里两侧都是替身，**两侧替身都按上游的假设回话**，
于是"页面点了没反应"这一类断链谁也不会红。`modify` 解决不了冲突的
缺陷就是这么漏的——单测只测了 accept 阻断，没测 modify 放行；只有把
"起真服务、走真 HTTP、看真状态码"跑一遍才抓得到。

只依赖标准库。会话令牌走 `Authorization: Bearer`（与 cookie 等价，见
`internal/delivery/siteserver/session.go`），这样脚本不需要 cookie 罐。
"""

import json
import sys
import urllib.error
import urllib.request

BASE = (sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8082").rstrip("/")
TOKEN = [""]
FAILS = []


def call(method, path, body=None, need_auth=True):
    data = None
    if body is not None:
        data = json.dumps(body, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(BASE + path, data=data, method=method)
    req.add_header("Content-Type", "application/json")
    if need_auth and TOKEN[0]:
        req.add_header("Authorization", "Bearer " + TOKEN[0])
    try:
        with urllib.request.urlopen(req, timeout=120) as r:
            raw = r.read().decode("utf-8")
            return r.status, (json.loads(raw) if raw.strip() else {})
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8")
        try:
            return e.code, json.loads(raw) if raw.strip() else {}
        except ValueError:
            return e.code, {"raw": raw}


def check(name, cond, detail=""):
    print(("  PASS " if cond else "  FAIL ") + name + ("" if cond else "  << " + str(detail)))
    if not cond:
        FAILS.append(name)


TYPED = (
    "阈值：主变油温超过 85 摄氏度且持续 30 分钟以上 则 立即降容运行并把负荷转移至备用变压器\n"
    "误区：只看油温单点越限就急着停运，短时越限且风机正常时先降容观察即可\n"
    "例外：单母线接线方式下没有备用变压器可用，此时只能联系调度申请紧急限电\n"
    "处置路径：降容转移负荷 → 观察油温趋势 → 风机故障则申请停运检修"
)

print("[1] 注册 / 登录")
st, _ = call("POST", "/api/portal/register", {
    "username": "e2e.engineer", "password": "E2e!Passw0rd-2026",
    "tenant_id": "platform", "idempotency_key": "reg-e2e-001"}, need_auth=False)
check("注册 201", st == 201, st)
st, sess = call("POST", "/api/portal/login", {
    "username": "e2e.engineer", "password": "E2e!Passw0rd-2026", "tenant_id": "platform"}, need_auth=False)
check("登录 200 且发令牌", st == 200 and sess.get("token"), st)
TOKEN[0] = sess.get("token", "")

print("[2] 录入文本经验 → 自动萃取只到草稿")
st, ref1 = call("POST", "/api/portal/experience", {
    "kind": "text", "domain": "power-ops", "content": TYPED, "idempotency_key": "exp-1"})
check("归档 201", st == 201, st)
check("distill_status=drafted", ref1.get("distill_status") == "drafted", ref1.get("distill_status"))
DRAFT1 = ref1.get("distill_draft_id", "")
check("带回草稿标识", bool(DRAFT1), ref1)

print("[3] 查草稿")
st, d1 = call("GET", "/api/portal/experience/drafts/" + DRAFT1)
check("草稿 200", st == 200, st)
check("状态 draft", d1.get("status") == "draft", d1.get("status"))
check("四条要素齐备", len(d1.get("entries") or []) == 4, len(d1.get("entries") or []))
check("来源可追回", all(e.get("source_refs") for e in d1.get("entries") or []), "缺 source_refs")
check("门禁未评估如实标 false", d1.get("evaluated") is False, d1.get("evaluated"))

print("[4] 确认固化（全部接受）")
decisions = [{"entry_id": e["id"], "action": "accept"} for e in d1["entries"]]
st, res1 = call("POST", "/api/portal/experience/drafts/%s/confirm" % DRAFT1,
                {"decisions": decisions, "idempotency_key": "cfm-1"})
check("确认 200", st == 200, (st, res1))
check("固化四条", len(res1.get("entry_ids") or []) == 4, res1)
check("包版本前进", res1.get("package_version") == "1.0.1" and res1.get("previous_version") == "1.0.0", res1)

print("[5] 幂等重放 / 重复确认")
st, res2 = call("POST", "/api/portal/experience/drafts/%s/confirm" % DRAFT1,
                {"decisions": decisions, "idempotency_key": "cfm-1"})
check("同键重放 replayed=true", st == 200 and res2.get("replayed") is True, (st, res2))
check("重放版本不变", res2.get("package_version") == res1.get("package_version"), res2)
st, err2 = call("POST", "/api/portal/experience/drafts/%s/confirm" % DRAFT1,
                {"decisions": decisions[:1], "idempotency_key": "cfm-2"})
check("新键重复确认 409-003", st == 409 and err2.get("error", {}).get("code") == "EXT-409-003", (st, err2))

print("[6] 同内容再录入 → 冲突检出")
st, ref2 = call("POST", "/api/portal/experience", {
    "kind": "text", "domain": "power-ops", "content": TYPED, "idempotency_key": "exp-2"})
check("二次归档 201", st == 201, st)
DRAFT2 = ref2.get("distill_draft_id", "")
st, d2 = call("GET", "/api/portal/experience/drafts/" + DRAFT2)
check("二次草稿 200", st == 200, st)
conflicted = [e for e in d2.get("entries") or [] if e.get("conflicts")]
check("检出冲突条目", len(conflicted) >= 1, [e.get("conflicts") for e in d2.get("entries") or []])

print("[7] 冲突处置：accept 阻断 / modify 放行")
st, err3 = call("POST", "/api/portal/experience/drafts/%s/confirm" % DRAFT2,
                {"decisions": [{"entry_id": e["id"], "action": "accept"} for e in d2["entries"]],
                 "idempotency_key": "cfm-3"})
check("accept 冲突条目 422-002", st == 422 and err3.get("error", {}).get("code") == "EXT-422-002", (st, err3))
mod_decisions = []
for e in d2["entries"]:
    if e.get("conflicts"):
        mod_decisions.append({"entry_id": e["id"], "action": "modify",
                              "content": e["content"] + "（本条已改写，与包内旧条目二选一）"})
    else:
        mod_decisions.append({"entry_id": e["id"], "action": "accept"})
st, res3 = call("POST", "/api/portal/experience/drafts/%s/confirm" % DRAFT2,
                {"decisions": mod_decisions, "idempotency_key": "cfm-4"})
check("modify 解决冲突并放行", st == 200 and res3.get("entry_ids"), (st, res3))
st, d2b = call("GET", "/api/portal/experience/drafts/" + DRAFT2)
check("二次草稿 confirmed", d2b.get("status") == "confirmed", d2b.get("status"))
check("包版本再前进", d2b.get("package_version") == "1.0.2", d2b.get("package_version"))

print("[8] 只支持文字与语音：图片 / 视频新写入必须被拒，语音保留诚实态")
for kind, ct in (("image", "image/jpeg"), ("video", "video/mp4")):
    st, err = call("POST", "/api/portal/experience", {
        "kind": kind, "domain": "power-ops",
        "media_ref": "obj://aei/raw/e2e-%s.bin" % kind, "content_type": ct,
        "idempotency_key": "exp-%s" % kind})
    check("%s 新写入被拒" % kind, st >= 400 and err.get("field") == "kind", (st, err))

st, ref_voice = call("POST", "/api/portal/experience", {
    "kind": "voice", "domain": "power-ops",
    "media_ref": "obj://aei/raw/e2e-voice.bin", "content_type": "audio/mpeg",
    "idempotency_key": "exp-voice"})
check("voice 归档 201", st == 201, st)
check("voice distill_status=pending_transcript", ref_voice.get("distill_status") == "pending_transcript", ref_voice.get("distill_status"))
check("voice 不编草稿", not ref_voice.get("distill_draft_id"), ref_voice)

print("[9] 待转写原料手动萃取应被拒")
st, err4 = call("POST", "/api/portal/experience/distill", {
    "domain": "power-ops", "raw_ids": [ref_voice.get("record_id")], "idempotency_key": "dst-pending"})
check("待转写原料萃取被拒", st >= 400, (st, err4))

print("[10] 静态交付面")
for path, want_ct in (("/portal/distill", "text/html"), ("/portal/experience", "text/html")):
    req = urllib.request.Request(BASE + path)
    with urllib.request.urlopen(req, timeout=30) as r:
        ct = r.headers.get("Content-Type", "")
        body = r.read()
    check("SPA 回退 %s" % path, want_ct in ct and b"/assets/" in body, ct)

print()
if FAILS:
    print("结果：%d 项失败" % len(FAILS))
    for f in FAILS:
        print(" -", f)
    sys.exit(1)
print("结果：全部通过")
