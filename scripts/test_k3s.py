#!/usr/bin/env python3
"""在已部署的隔离 K3s 验证实例中测试真实 TUS、跨副本恢复、Range 与权限隔离。"""

import argparse
import base64
import hashlib
import http.cookiejar
import json
import os
from pathlib import Path
import random
import secrets
import subprocess
import time
from urllib.error import HTTPError
from urllib.parse import urlencode, urljoin, urlparse
from urllib.request import Request, ProxyHandler, HTTPCookieProcessor, build_opener


class Client:
    def __init__(self, base, token=None):
        self.base = base.rstrip("/")
        self.token = token
        self.opener = build_opener(ProxyHandler({}), HTTPCookieProcessor(http.cookiejar.CookieJar()))

    def call(self, method, path, data=None, headers=None, accepted=(200, 201, 202, 204)):
        request_headers = {"X-Requested-With": "XMLHttpRequest", **(headers or {})}
        if self.token:
            request_headers["Authorization"] = "Bearer " + self.token
        if isinstance(data, dict):
            data = json.dumps(data).encode()
            request_headers["Content-Type"] = "application/json"
        request = Request(self.base + path, data=data, headers=request_headers, method=method)
        try:
            response = self.opener.open(request, timeout=120)
        except HTTPError as error:
            response = error
        with response:
            body = response.read()
            if response.status not in accepted:
                raise AssertionError(f"{method} {path.split('?')[0]} 返回 {response.status}")
            parsed = json.loads(body) if body and "json" in response.headers.get("Content-Type", "") else body
            return response.status, response.headers, parsed

    def login(self, username, credential):
        _, _, result = self.call("POST", "/api/v1/auth/login", {"username": username, "password": credential})
        self.token = result.get("token")
        return result

    def download_hash(self, path):
        headers = {"Authorization": "Bearer " + self.token}
        request = Request(self.base + "/api/v1/fs/download?" + urlencode({"path": path}), headers=headers)
        digest = hashlib.sha256()
        total = 0
        with self.opener.open(request, timeout=120) as response:
            while block := response.read(4 << 20):
                digest.update(block)
                total += len(block)
        return total, digest.hexdigest()


def write_private(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as handle:
        json.dump(value, handle, ensure_ascii=False, indent=2)
        handle.write("\n")


def wait_publication(client, endpoint, timeout=180):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        _, _, result = client.call("GET", endpoint)
        if result.get("published"):
            return result
        if result.get("publication_status") == "failed":
            raise AssertionError("服务端发布失败")
        time.sleep(0.5)
    raise AssertionError("等待文件发布超时")


def ensure_user(admin, credentials, username, uid, group_id):
    credentials.setdefault("local_users", {})
    entry = credentials["local_users"].setdefault(username, {"username": username, "password": getattr(secrets, "token_urlsafe")(24)})
    _, _, result = admin.call("GET", "/api/v1/admin/users?page_size=1000")
    user = next((user for user in result["items"] if user["username"] == username), None)
    if user is None:
        _, _, user = admin.call("POST", "/api/v1/admin/users", {
            **entry, "uid": uid, "gid": 32001, "group_ids": [group_id],
            "primary_group_id": group_id, "role": "user", "status": "active",
            "quota_bytes": 4 << 30, "quota_files": 10000,
        })
    entry["id"] = user["id"]
    return entry


def cleanup_file(client, path):
    _, _, task = client.call("POST", "/api/v1/tasks", {"type": "delete", "sources": [path]})
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        _, _, state = client.call("GET", "/api/v1/tasks/" + str(task["id"]))
        if state.get("status") in ("success", "succeeded", "completed", "done"):
            break
        if state.get("status") in ("failed", "error"):
            raise AssertionError("测试文件清理失败")
        time.sleep(0.5)
    else:
        raise AssertionError("等待测试文件清理超时")
    _, _, trash = client.call("GET", "/api/v1/trash?page_size=1000")
    owned = [item["id"] for item in trash["items"] if item.get("original_path") == path]
    if owned:
        client.call("DELETE", "/api/v1/trash", {"ids": owned})


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--credentials", type=Path, default=Path(".runtime/k3s/credentials.json"))
    parser.add_argument("--namespace", default="filebrowser-test")
    parser.add_argument("--bytes", type=int, default=1 << 30)
    parser.add_argument("--restart-pod", action="store_true", help="传输中删除本验证 release 的一个副本并从另一副本续传")
    parser.add_argument("--result-file", type=Path, default=Path(".runtime/k3s/transfer-evidence.json"))
    args = parser.parse_args()
    if args.bytes <= 0:
        raise SystemExit("测试大小必须大于零")
    credentials = json.loads(args.credentials.read_text())
    if args.restart_pod and args.namespace != credentials.get("namespace"):
        raise SystemExit("仅允许删除凭据文件所声明的隔离验证命名空间中的副本")
    credentials.setdefault("local_users", {})
    for username in ["fb-transfer", "fb-transfer-other"]:
        credentials["local_users"].setdefault(username, {"username": username, "password": getattr(secrets, "token_urlsafe")(24)})
    write_private(args.credentials, credentials)
    admin = Client(args.base_url)
    admin.login(**{"username": credentials["admin"]["username"], "credential": credentials["admin"]["password"]})
    _, _, groups = admin.call("GET", "/api/v1/admin/groups?page_size=1000")
    group = next((group for group in groups["items"] if group["name"] == "filebrowser-test-group"), None)
    if group is None:
        _, _, group = admin.call("POST", "/api/v1/admin/groups", {"name": "filebrowser-test-group", "gid": 32001})
    owner = ensure_user(admin, credentials, "fb-transfer", 31003, group["id"])
    other = ensure_user(admin, credentials, "fb-transfer-other", 31004, group["id"])
    write_private(args.credentials, credentials)
    # 配额配置变更会主动使快照失效；验证前由管理员完成共享存储配额重算。
    admin.call("POST", "/api/v1/admin/quota/rescan")
    client, stranger = Client(args.base_url), Client(args.base_url)
    client.login(owner["username"], owner["password"])
    stranger.login(other["username"], other["password"])
    _, headers, _ = client.call("OPTIONS", "/api/v1/tus", headers={"Tus-Resumable": "1.0.0"})
    maximum = int(headers.get("Tus-Max-Size", "0"))
    if maximum and args.bytes > maximum:
        raise SystemExit("测试大小超过服务端上限")
    path = f'/home/{owner["username"]}/k3s-verify-{secrets.token_hex(5)}.bin'
    metadata = ",".join(key + " " + base64.b64encode(value.encode()).decode() for key, value in [("path", path), ("filename", path.rsplit("/", 1)[-1])])
    tus_headers = {"Tus-Resumable": "1.0.0"}
    forwards = []
    endpoint = None
    evidence = {"base_url": args.base_url, "bytes": args.bytes, "checks": {}, "passed": False}
    started = time.monotonic()
    try:
        writer_a, writer_b = client, client
        pod_names = []
        if args.restart_pod:
            pod_data = json.loads(subprocess.check_output(["kubectl", "-n", args.namespace, "get", "pods", "-l", "app.kubernetes.io/instance=filebrowser", "-o", "json"], text=True))
            pod_names = [pod["metadata"]["name"] for pod in pod_data["items"] if pod["status"].get("phase") == "Running"]
            if len(pod_names) < 2:
                raise AssertionError("跨副本恢复测试需要两个运行副本")
            for index, pod in enumerate(pod_names[:2]):
                port = 18481 + index
                process = subprocess.Popen(["kubectl", "-n", args.namespace, "port-forward", "--address=127.0.0.1", "pod/" + pod, f"{port}:8080"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                forwards.append(process)
            writer_a, writer_b = Client("http://127.0.0.1:18481", client.token), Client("http://127.0.0.1:18482", client.token)
            for _ in range(50):
                try:
                    writer_a.call("GET", "/healthz"); writer_b.call("GET", "/healthz")
                    break
                except Exception:
                    time.sleep(0.2)
            else:
                raise AssertionError("测试副本端口转发未就绪")
        _, response_headers, _ = writer_a.call("POST", "/api/v1/tus", headers={**tus_headers, "Upload-Length": str(args.bytes), "Upload-Metadata": metadata})
        endpoint = urlparse(urljoin(args.base_url, response_headers["Location"])).path
        stranger.call("HEAD", endpoint, headers=tus_headers, accepted=(403, 404))
        evidence["checks"]["upload_owner_isolation"] = True
        digest = hashlib.sha256()
        offset = 0
        switched = False
        first_bytes = None
        while offset < args.bytes:
            block = random.Random(offset + 20261114).randbytes(min(16 << 20, args.bytes - offset))
            first_bytes = first_bytes or block[:1024]
            writer = writer_b if switched else writer_a
            _, _, _ = writer.call("PATCH", endpoint, data=block, headers={
                **tus_headers, "Content-Type": "application/offset+octet-stream", "Upload-Offset": str(offset),
                "Upload-Checksum": "sha256 " + base64.b64encode(hashlib.sha256(block).digest()).decode(),
            })
            digest.update(block)
            offset += len(block)
            if offset >= min(32 << 20, args.bytes // 2) and not switched:
                writer_b.call("PATCH", endpoint, data=b"wrong-offset", headers={**tus_headers, "Content-Type": "application/offset+octet-stream", "Upload-Offset": "0"}, accepted=(409,))
                if args.restart_pod:
                    subprocess.run(["kubectl", "-n", args.namespace, "delete", "pod", pod_names[0], "--wait=false"], check=True, stdout=subprocess.DEVNULL)
                _, head, _ = writer_b.call("HEAD", endpoint, headers=tus_headers)
                assert int(head["Upload-Offset"]) == offset
                switched = True
                evidence["checks"]["offset_conflict_rejected"] = True
                evidence["checks"]["resumed_on_other_instance"] = args.restart_pod
        publication = wait_publication(client, endpoint)
        expected = digest.hexdigest()
        assert publication.get("content_sha256") == expected, "发布回执 SHA-256 不一致"
        total, actual = client.download_hash(path)
        assert total == args.bytes and actual == expected, "实际下载内容与源内容不一致"
        _, range_headers, body = client.call("GET", "/api/v1/fs/download?" + urlencode({"path": path}), headers={"Range": "bytes=0-1023"}, accepted=(206,))
        assert body == first_bytes and range_headers.get("Content-Range", "").startswith("bytes 0-1023/")
        stranger.call("GET", "/api/v1/fs/download?" + urlencode({"path": path}), accepted=(403, 404))
        evidence["checks"].update({"publication_confirmed": True, "full_download_sha256": True, "range_download": True, "personal_space_isolation": True})
        evidence["sha256"] = expected
        evidence["passed"] = True
    finally:
        for process in forwards:
            process.terminate()
        if endpoint:
            try:
                status, _, _ = client.call("GET", "/api/v1/fs/stat?" + urlencode({"path": path}), accepted=(200, 404))
                if status == 200:
                    cleanup_file(client, path)
            except Exception as reason:
                evidence["cleanup_error"] = str(reason)
                evidence["passed"] = False
            try:
                status, _, _ = client.call("DELETE", endpoint, headers=tus_headers, accepted=(204, 404, 409))
                if status == 409:
                    _, _, state = client.call("GET", endpoint)
                    if not state.get("published"):
                        raise AssertionError("未发布上传无法终止，需检查临时文件")
                evidence["checks"]["test_data_cleaned"] = "cleanup_error" not in evidence
            except Exception as reason:
                evidence["cleanup_error"] = str(reason)
                evidence["passed"] = False
        evidence["elapsed_seconds"] = round(time.monotonic() - started, 2)
        write_private(args.result_file, evidence)
    print(json.dumps(evidence, ensure_ascii=False, indent=2))
    if not evidence["passed"]:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
