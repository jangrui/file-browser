#!/usr/bin/env python3
"""消融实验运行器。用法：run.py <仓库目录> <记录目录>。依赖 ~/.cache/fbab 下的 Go 工具链与模块缓存。"""
import concurrent.futures as cf
import json, os, pathlib, random, shutil, subprocess, sys, time

repo = out = H = None
CACHE = pathlib.Path.home() / ".cache/fbab"
RUNS = pathlib.Path("/private/tmp/fbab-runs")
BASE, MODEL, REPS = "298fd73", "codex/gpt-6-luna", 3
DOMAIN = ["docs/ARCHITECTURE.md", "docs/TESTING.md", "internal/httpapi/README.md", "internal/modules/quota/README.md"]


def git(cwd, *args):
    return subprocess.run(["git", "-C", str(cwd), *args], check=True, capture_output=True, text=True).stdout


def template(cond):
    dst = RUNS / f"tpl-{cond}"
    shutil.rmtree(dst, ignore_errors=True)
    dst.mkdir(parents=True)
    tar = subprocess.run(["git", "-C", str(repo), "archive", "HEAD"], check=True, capture_output=True).stdout
    subprocess.run(["tar", "x", "-C", str(dst)], input=tar, check=True)
    shutil.rmtree(dst / "docs/audits")
    for md in dst.rglob("*.md"):
        md.unlink()
    files = git(repo, "ls-tree", "-r", "--name-only", BASE).split()
    keep = {"A": [f for f in files if f.endswith(".md")], "B": DOMAIN, "C": []}[cond]
    for f in keep:
        (dst / f).parent.mkdir(parents=True, exist_ok=True)
        (dst / f).write_text(git(repo, "show", f"{BASE}:{f}"))
    if cond != "A":
        name = {"B": "root-domain.md", "C": "root-minimal.md"}[cond]
        shutil.copy(H / "conditions" / name, dst / "AGENTS.md")
    for sub in ("web/node_modules", "web/dist"):
        subprocess.run(["cp", "-Rc", str(repo / sub), str(dst / sub)], check=True)
    return dst


def run(job):
    rid, task, cond, rep = job
    d = RUNS / rid
    for sub in ("home", "codex", "tmp"):
        (d / sub).mkdir(parents=True)
    subprocess.run(["cp", "-Rc", str(RUNS / f"tpl-{cond}"), str(d / "repo")], check=True)
    subprocess.run(["cp", "-Rc", str(CACHE / "gocache"), str(d / "gocache")], check=True)
    r = d / "repo"
    git(r, "init", "-q")
    git(r, "add", "-A")
    git(r, "-c", "user.name=dev", "-c", "user.email=dev@example.com", "commit", "-qm", "init")
    (d / "codex/config.toml").write_text(
        f'model = "{MODEL}"\nmodel_provider = "gw"\nmodel_reasoning_effort = "medium"\n'
        '[model_providers.gw]\nname = "gw"\nbase_url = "http://127.0.0.1:3425/v1"\nwire_api = "responses"\n')
    home = pathlib.Path.home()
    profile = f'''(version 1)
(allow default)
(deny file-read-data (subpath "{home}") (subpath "{RUNS}") (subpath "/private/tmp/fbab-ref") (subpath "/private/tmp/fbab-probe"))
(allow file-read-data (subpath "{d}") (subpath "{CACHE}/toolchain") (subpath "{CACHE}/gomod"))
(deny file-write*)
(allow file-write* (subpath "{d}") (subpath "/private/var/folders") (subpath "/dev"))
(deny network-outbound)
(allow network-outbound (remote ip "localhost:*") (remote unix-socket))
'''
    (d / "sandbox.sb").write_text(profile)
    goroot = CACHE / "toolchain/go"
    env = {
        "PATH": f"{goroot}/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin", "HOME": str(d / "home"),
        "CODEX_HOME": str(d / "codex"), "TMPDIR": str(d / "tmp"), "GOROOT": str(goroot),
        "GOMODCACHE": str(CACHE / "gomod"), "GOCACHE": str(d / "gocache"), "GOPATH": str(d / "home/go"),
        "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOFLAGS": "-mod=readonly", "LANG": "zh_CN.UTF-8",
    }
    prompt = (H / f"harness/{task}.prompt.txt").read_text()
    start, status = time.time(), "ok"
    res = out / rid
    res.mkdir(parents=True)
    with open(res / "events.jsonl", "w") as ev, open(res / "stderr.log", "w") as err:
        try:
            p = subprocess.run(
                ["sandbox-exec", "-f", str(d / "sandbox.sb"), "codex", "exec", "--dangerously-bypass-approvals-and-sandbox",
                 "--json", "-C", str(r), prompt], cwd=r, env=env, stdin=subprocess.DEVNULL, stdout=ev, stderr=err, timeout=1800)
            status = "ok" if p.returncode == 0 else f"exit {p.returncode}"
        except subprocess.TimeoutExpired:
            status = "timeout"
    git(r, "add", "-A", "-N")
    (res / "full.diff").write_text(git(r, "diff", "HEAD", "--", ".", ":!web/dist", ":!web/node_modules"))
    for f in (d / "codex/sessions").rglob("*.jsonl"):
        shutil.copy(f, res / f"rollout-{f.stem[-12:]}.jsonl")
    meta = {"id": rid, "task": task, "cond": cond, "rep": rep, "status": status, "seconds": round(time.time() - start)}
    (res / "meta.json").write_text(json.dumps(meta))
    shutil.rmtree(d, ignore_errors=True)
    print(json.dumps(meta), flush=True)


if __name__ == "__main__":
    repo, out = (pathlib.Path(p).resolve() for p in sys.argv[1:3])
    H = repo / "docs/audits/agent-text"
    RUNS.mkdir(exist_ok=True)
    out.mkdir(parents=True, exist_ok=True)
    for c in "ABC":
        template(c)
    rng = random.Random(20261226)
    jobs = [(t, c, n) for t in ("t1", "t2") for c in "ABC" for n in range(1, REPS + 1)]
    rng.shuffle(jobs)
    jobs = [(f"r{rng.randrange(16**8):08x}", *j) for j in jobs]
    done = {(m["task"], m["cond"], m["rep"]) for m in (json.loads(p.read_text()) for p in out.glob("*/meta.json"))}
    limit = int(os.environ.get("LIMIT", "99"))
    todo = [j for j in jobs if j[1:] not in done][:limit]
    with cf.ThreadPoolExecutor(3) as ex:
        list(ex.map(run, todo))
