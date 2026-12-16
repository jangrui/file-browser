#!/usr/bin/env python3
"""在一次性 Docker RustFS 中测试 S3 后端，退出时删除测试容器。

默认使用已核实的 rustfs/rustfs:latest；可用 FB_TEST_S3_IMAGE 覆盖镜像。
服务数据只写入容器 tmpfs，不挂载宿主数据卷；凭据只通过 Docker 环境变量传入。
设置 FB_TEST_S3_ENABLED=1 时，脚本会调用 TestRealEndpoint。
"""
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import time

root = Path(__file__).resolve().parents[1]
container = "filebrowser-test-s3-" + secrets.token_hex(4)
access_key = "fb" + secrets.token_hex(10)
secret_key = secrets.token_urlsafe(32)
bucket = "fb-test-" + secrets.token_hex(6)
image = os.environ.get("FB_TEST_S3_IMAGE", "rustfs/rustfs:latest")
started = False


def docker(*args, check=False, capture=False):
    command = ["docker", *args]
    if capture:
        return subprocess.check_output(command, text=True)
    return subprocess.run(command, check=check, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)


try:
    try:
        image_info = json.loads(docker("image", "inspect", image, capture=True))[0]
    except (subprocess.CalledProcessError, IndexError, json.JSONDecodeError) as error:
        raise RuntimeError(
            f"无法读取镜像 {image}，请先显式拉取已核实镜像: {error}"
        ) from error
    digests = image_info.get("RepoDigests") or []
    image_id = image_info.get("Id", "")
    print(f"测试镜像: {image}")
    print(f"镜像 ID: {image_id}")
    if digests:
        print("镜像摘要: " + ", ".join(digests))

    container_env = os.environ.copy()
    container_env.update(
        RUSTFS_ACCESS_KEY=access_key,
        RUSTFS_SECRET_KEY=secret_key,
        RUSTFS_ADDRESS=":9000",
        RUSTFS_CONSOLE_ENABLE="false",
    )
    run = subprocess.run(
        [
            "docker", "run", "-d", "--rm", "--name", container,
            "-p", "127.0.0.1::9000",
            "--tmpfs", "/data:rw,size=256m,mode=0777",
            "--tmpfs", "/logs:rw,size=32m,mode=0777",
            "-e", "RUSTFS_ACCESS_KEY",
            "-e", "RUSTFS_SECRET_KEY",
            "-e", "RUSTFS_ADDRESS",
            "-e", "RUSTFS_CONSOLE_ENABLE",
            image,
            "--address", ":9000",
            "/data",
        ],
        env=container_env,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        text=True,
    )
    if run.returncode != 0:
        raise RuntimeError(f"启动 RustFS 失败: {run.stderr.strip()}")
    started = True

    info = json.loads(docker("inspect", container, capture=True))[0]
    bindings = info.get("NetworkSettings", {}).get("Ports", {}).get("9000/tcp") or []
    if not bindings:
        raise RuntimeError("RustFS 未分配宿主端口")
    port = bindings[0]["HostPort"]
    endpoint = f"127.0.0.1:{port}"
    deadline = time.monotonic() + 45
    probe = ["docker", "exec", container, "sh", "-ec", "curl -fsS http://127.0.0.1:9000/health >/dev/null"]
    while True:
        result = subprocess.run(probe, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if result.returncode == 0:
            break
        running = subprocess.run(
            ["docker", "inspect", "--format", "{{.State.Running}}", container],
            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True,
        )
        if running.stdout.strip() != "true":
            logs = subprocess.run(
                ["docker", "logs", container], stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT, text=True,
            ).stdout
            raise RuntimeError(f"RustFS 提前退出:\n{logs}")
        if time.monotonic() > deadline:
            logs = subprocess.run(
                ["docker", "logs", container], stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT, text=True,
            ).stdout
            raise RuntimeError(f"RustFS 健康检查超时:\n{logs}")
        time.sleep(0.5)

    print(f"临时端点: http://{endpoint}")
    print(f"临时 bucket: {bucket}")
    test_env = os.environ.copy()
    test_env.update(
        FB_TEST_S3_ENABLED="1",
        FB_TEST_S3_ENDPOINT=endpoint,
        FB_TEST_S3_ACCESS_KEY=access_key,
        FB_TEST_S3_SECRET_KEY=secret_key,
        FB_TEST_S3_BUCKET=bucket,
        FB_TEST_S3_REGION="us-east-1",
        FB_TEST_S3_USE_SSL="false",
    )
    result = subprocess.run(
        ["go", "test", "./internal/modules/s3fs", "-run", "^TestRealEndpoint$", "-count=1", "-v"],
        cwd=root,
        env=test_env,
    )
    if result.returncode != 0:
        logs = subprocess.run(
            ["docker", "logs", container], stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT, text=True,
        ).stdout
        print("RustFS 容器日志:", file=sys.stderr)
        print(logs, file=sys.stderr)
    sys.exit(result.returncode)
finally:
    if started:
        subprocess.run(
            ["docker", "rm", "-f", container],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
