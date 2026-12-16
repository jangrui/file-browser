#!/usr/bin/env python3
"""在一次性 Docker PostgreSQL 中测试跨实例续传，退出时删除测试容器。"""
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import time
from urllib.parse import quote

root = Path(__file__).resolve().parents[1]
container = "filebrowser-test-pg-" + secrets.token_hex(4)
credential = secrets.token_urlsafe(32)
container_env = os.environ.copy()
container_env.update(POSTGRES_USER="filebrowser", POSTGRES_DB="filebrowser", POSTGRES_PASSWORD=credential)
started = False
try:
    subprocess.run([
        "docker", "run", "-d", "--rm", "--name", container,
        "-p", "127.0.0.1::5432", "--tmpfs", "/var/lib/postgresql/data",
        "-e", "POSTGRES_USER", "-e", "POSTGRES_DB", "-e", "POSTGRES_PASSWORD",
        "postgres:16-alpine",
    ], env=container_env, check=True, stdout=subprocess.DEVNULL)
    started = True
    deadline = time.monotonic() + 40
    while True:
        probe = subprocess.run(["docker", "exec", container, "pg_isready", "-U", "filebrowser"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if probe.returncode == 0:
            break
        if time.monotonic() > deadline:
            raise RuntimeError("测试 PostgreSQL 启动超时")
        time.sleep(0.5)
    info = json.loads(subprocess.check_output(["docker", "inspect", container]))[0]
    port = info["NetworkSettings"]["Ports"]["5432/tcp"][0]["HostPort"]
    test_env = os.environ.copy()
    test_env["FB_TEST_POSTGRES_DSN"] = f"postgres://filebrowser:{quote(credential, safe='')}@127.0.0.1:{port}/filebrowser?sslmode=disable"
    result = subprocess.run(["go", "test", "./internal/integration", "-run", "TestPostgres", "-count=1", "-v"], cwd=root, env=test_env)
    sys.exit(result.returncode)
finally:
    if started:
        subprocess.run(["docker", "rm", "-f", container], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
