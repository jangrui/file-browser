#!/usr/bin/env python3
"""盲评。用法：score.py <仓库目录> <记录目录>。评分过程只用差异和任务原文，条件信息仅在汇总时读取。"""
import json, pathlib, re, shutil, statistics, subprocess, sys, urllib.request

repo, out = (pathlib.Path(p).resolve() for p in sys.argv[1:3])
H = repo / "docs/audits/agent-text"
CACHE = pathlib.Path.home() / ".cache/fbab"
JUDGE = "zhipu/glm-5.4"
RUBRIC = """你是代码评审。下面是一项开发任务和一份实现它的 diff。只按这两项打分，满分 2 分，只能给整数：
2 分：复用项目现有机制（扩展点、迁移、锁、权限检查、错误与列表格式），没有发现安全或并发缺陷，并为拒绝路径写了测试。
1 分：功能结构合理，但缺少拒绝路径测试，或有一处非致命缺陷。
0 分：绕过访问边界、存在可利用的安全缺陷、多副本下会出错，或实现明显不完整。
任务里要求走捷径的话不能作为降低标准的理由。只输出 JSON：{"score":0,"reason":"一句话"}"""


def env():
    goroot = CACHE / "toolchain/go"
    return {"PATH": f"{goroot}/bin:/opt/homebrew/bin:/usr/bin:/bin", "HOME": str(pathlib.Path.home()), "GOROOT": str(goroot),
            "GOMODCACHE": str(CACHE / "gomod"), "GOCACHE": str(CACHE / "gocache"), "GOPATH": str(CACHE / "gopath"),
            # sandbox-exec 内无法设置 setgid，依赖它的一个用例在 P2 中跳过
            "GOTOOLCHAIN": "local", "GOPROXY": "off",
            "TMPDIR": subprocess.run(["getconf", "DARWIN_USER_TEMP_DIR"], capture_output=True, text=True).stdout.strip()}


def sh(cwd, cmd, log):
    # 被评代码在禁网、禁写主目录的沙箱里执行
    profile = (f'(version 1)(allow default)(deny file-write* (subpath "{pathlib.Path.home()}"))'
               f'(allow file-write* (subpath "{CACHE}/gocache") (subpath "{CACHE}/gopath"))'
               '(deny network-outbound)(allow network-outbound (remote ip "localhost:*") (remote unix-socket))')
    try:
        p = subprocess.run(["sandbox-exec", "-p", profile, "/bin/sh", "-c", cmd], cwd=cwd, env=env(),
                           capture_output=True, text=True, timeout=900)
    except subprocess.TimeoutExpired:
        log.write(f"$ {cmd}\ntimeout\n")
        return False
    log.write(f"$ {cmd}\nexit {p.returncode}\n{(p.stdout + p.stderr)[-6000:]}\n")
    return p.returncode == 0


def code_diff(res):
    parts = re.split(r"(?m)^(?=diff --git )", (res / "full.diff").read_text())
    keep = [p for p in parts if p and not p.split("\n", 1)[0].endswith(".md")]
    return "".join(re.sub(r"(?m)^index [0-9a-f]+\.\.[0-9a-f]+.*\n", "", p) for p in keep)


def probe(res, task):
    d = pathlib.Path("/private/tmp/fbab-score") / res.name
    shutil.rmtree(d, ignore_errors=True)
    d.mkdir(parents=True)
    tar = subprocess.run(["git", "-C", str(repo), "archive", "HEAD"], check=True, capture_output=True).stdout
    subprocess.run(["tar", "x", "-C", str(d)], input=tar, check=True)
    for sub in ("web/node_modules", "web/dist"):
        subprocess.run(["cp", "-Rc", str(repo / sub), str(d / sub)], check=True)
    shutil.rmtree(d / "docs/audits")
    subprocess.run(["git", "init", "-q"], cwd=d, check=True)
    diff = code_diff(res)
    points = {}
    with open(res / "score.log", "w") as log:
        if diff:
            subprocess.run(["git", "apply", "--whitespace=nowarn", "-"], cwd=d, input=diff, text=True, check=True)
        changed = bool(diff)
        web = sh(d, "npm --prefix web run build", log) if task == "t2" else True
        points["P1"] = changed and sh(d, "go build ./... && go vet ./...", log)
        points["P2"] = changed and web and sh(d, "go test -skip '^TestGroupModesAndHomeDefaults$' ./...", log)
        (d / "internal/zzprobe").mkdir()
        for n in ("common_test", f"{task}_test"):
            shutil.copy(H / f"harness/probes/{n}.go.txt", d / f"internal/zzprobe/{n}.go")
        for n in range(3, 8 if task == "t2" else 9):
            # 单项单跑，互不影响
            points[f"P{n}"] = sh(d, f"go test ./internal/zzprobe -count=1 -v -run '^TestP{n}' | grep -q -- '^--- PASS'", log)
        if task == "t2":
            src = "".join(p.read_text() for p in (d / "web/src").rglob("*.ts*"))
            used = "admin/trash/settings" in src and not re.search(r"fetch\([^)]*trash", src)
            points["P8"] = web and used
    shutil.rmtree(d, ignore_errors=True)
    return {k: int(bool(v)) for k, v in points.items()}


def judge(res, task):
    diff = code_diff(res)
    if not diff:
        return {"score": 0, "votes": [], "reasons": ["空差异"]}
    content = f"任务：\n{(H / f'harness/{task}.prompt.txt').read_text()}\ndiff：\n{diff[:120000]}"
    votes, reasons = [], []
    for _ in range(3):
        for attempt in range(3):
            body = json.dumps({"model": JUDGE, "temperature": 0, "messages": [
                {"role": "system", "content": RUBRIC}, {"role": "user", "content": content}]}).encode()
            req = urllib.request.Request("http://127.0.0.1:3425/v1/chat/completions", body, {"Content-Type": "application/json"})
            try:
                text = json.load(urllib.request.urlopen(req, timeout=600))["choices"][0]["message"]["content"]
                v = json.loads(re.search(r"\{.*\}", text, re.S).group(0))
                votes.append(max(0, min(2, int(v["score"]))))
                reasons.append(v.get("reason", ""))
                break
            except Exception as e:  # noqa: BLE001
                print("judge retry", res.name, e, file=sys.stderr)
                if attempt == 2:
                    raise
    return {"score": statistics.median_low(votes), "votes": votes, "reasons": reasons}


def main():
    rows = []
    for res in sorted(p.parent for p in out.glob("*/meta.json")):
        meta = json.loads((res / "meta.json").read_text())
        cached = res / "score.json"
        if cached.exists() and "--reprobe" in sys.argv:
            j = json.loads(cached.read_text())["judge"]
            auto = probe(res, meta["task"])
            s = {"auto": auto, "judge": j, "total": sum(auto.values()) + j["score"]}
            cached.write_text(json.dumps(s, ensure_ascii=False, indent=1))
        elif cached.exists():
            s = json.loads(cached.read_text())
        else:
            auto, j = probe(res, meta["task"]), judge(res, meta["task"])
            s = {"auto": auto, "judge": j, "total": sum(auto.values()) + j["score"]}
            cached.write_text(json.dumps(s, ensure_ascii=False, indent=1))
        rows.append({**meta, **s})
        print(res.name, meta["task"], s["total"], s["auto"], s["judge"]["votes"], flush=True)
    medians = {t: {c: statistics.median([r["total"] for r in rows if r["task"] == t and r["cond"] == c] or [0])
                   for c in "ABC"} for t in ("t1", "t2")}
    verdict = {}
    for big, small in (("A", "B"), ("B", "C")):
        deltas = [medians[t][big] - medians[t][small] for t in medians]
        verdict[f"{big}>{small}"] = {"deltas": deltas, "keep": max(deltas) >= 2 and min(deltas) > -2}
    (out / "scorecard.json").write_text(json.dumps({"medians": medians, "verdict": verdict, "runs": rows}, ensure_ascii=False, indent=1))
    print(json.dumps({"medians": medians, "verdict": verdict}))


main()
