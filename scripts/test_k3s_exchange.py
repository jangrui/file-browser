#!/usr/bin/env python3
"""K3s 双实例数据归集测试：真实 TUS 上传、SHA-256、复用和版本隔离。"""

import argparse
import base64
import hashlib
import importlib.util
from ipaddress import ip_network
import json
from pathlib import Path
import secrets
import time
from urllib.parse import quote, urlparse


def load_client_module():
    spec = importlib.util.spec_from_file_location("fb_test", "scripts/test_k3s.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--source-url", required=True, help="测试源实例 HTTP 基础地址")
parser.add_argument("--archive-url", required=True, help="本机可访问的归档实例 HTTP 基础地址")
parser.add_argument("--archive-service-url", required=True, help="源实例可访问的归档服务 HTTP 基础地址")
parser.add_argument("--allowed-cidr", type=ip_network, action="append", required=True, help="允许访问的目标网段，可重复")
parser.add_argument("--credentials", type=Path, default=Path(".runtime/k3s/credentials.json"))
args = parser.parse_args()
for url in (args.source_url, args.archive_url, args.archive_service_url):
    endpoint = urlparse(url)
    if endpoint.scheme not in ("http", "https") or not endpoint.hostname or endpoint.username is not None:
        parser.error("端点必须是有效的 HTTP 或 HTTPS 基础地址，且不含身份凭据")
archive_host = urlparse(args.archive_service_url).hostname

fb = load_client_module()
credentials_path = args.credentials
credentials = json.loads(credentials_path.read_text())
source = fb.Client(args.source_url)
archive = fb.Client(args.archive_url)
source.login(credentials["admin"]["username"], credentials["admin"]["password"])
archive.login(credentials["admin"]["username"], credentials["admin"]["password"])


def ensure_user(client, username, uid, password):
    _, _, payload = client.call("GET", "/api/v1/admin/users?page_size=1000")
    user = next((item for item in payload["items"] if item["username"] == username), None)
    if user is None:
        _, _, user = client.call("POST", "/api/v1/admin/users", {
            "username": username, "password": password, "uid": uid, "gid": uid,
            "role": "user", "status": "active", "quota_bytes": 0, "quota_files": 0,
        })
    return user


target_name = "exchange-target"
target_password = credentials["local_users"].get(target_name, {}).get("password")
if not target_password:
    target_password = getattr(secrets, "token_urlsafe")(24)
    credentials["local_users"][target_name] = {"username": target_name, "password": target_password}
    credentials_path.write_text(json.dumps(credentials, ensure_ascii=False, indent=2) + "\n")
    credentials_path.chmod(0o600)

source_username = credentials["local_users"]["fb-transfer"]["username"]
source_user = ensure_user(source, source_username, 31003, credentials["local_users"]["fb-transfer"]["password"])
target_user = ensure_user(archive, target_name, 31101, target_password)
target_client = fb.Client(args.archive_url)
target_client.login(target_name, target_password)

_, _, created = target_client.call("POST", "/api/v1/apikeys", {"name": "data-exchange-" + secrets.token_hex(4), "scope": "write"})
api_key = created["token"]

source_owner = fb.Client(args.source_url)
source_owner.login(source_username, credentials["local_users"]["fb-transfer"]["password"])
source_root = "/home/" + source_username + "/exchange-source"
source_owner.call("POST", "/api/v1/fs/mkdir", {"path": source_root}, accepted=(200, 201, 409))
content = ("K3s data exchange " + secrets.token_hex(16) + "\n").encode()
path = source_root + "/dataset.txt"


def upload_body(body):
    metadata = ",".join(
        key + " " + base64.b64encode(value.encode()).decode()
        for key, value in [("path", path), ("filename", "dataset.txt")]
    )
    source_owner.call("POST", "/api/v1/tus", data=body, headers={
        "Tus-Resumable": "1.0.0", "Upload-Length": str(len(body)), "Upload-Offset": "0",
        "Content-Type": "application/offset+octet-stream", "Upload-Metadata": metadata,
        "Upload-Checksum": "sha256 " + base64.b64encode(hashlib.sha256(body).digest()).decode(),
    })


upload_body(content)

# TUS 关闭并发布后再观察一次稳定修改时间，模拟夜间任务不在上传刚结束时扫描。
previous_mod = None
stable_deadline = time.time() + 10
while time.time() < stable_deadline:
    _, _, stat = source_owner.call("GET", "/api/v1/fs/stat?path=" + path)
    current_mod = stat["mod_time"]
    if current_mod == previous_mod:
        break
    previous_mod = current_mod
    time.sleep(0.5)
else:
    raise RuntimeError("源文件修改时间未稳定")

for key, value in {
    "dataexchange.allow_http": True,
    "dataexchange.allowed_cidrs": [str(cidr) for cidr in args.allowed_cidr],
    "dataexchange.allowed_hosts": [archive_host],
}.items():
    source.call("POST", "/api/v1/admin/settings", {"key": key, "value": value})

job_name = "exchange-" + secrets.token_hex(4)
_, _, job = source.call("POST", "/api/v1/admin/data-exchange/jobs/", {
    "name": job_name, "enabled": True, "source_user_id": source_user["id"],
    "source_root": source_root,
    "target_base_url": args.archive_service_url,
    "target_root": "/home/" + target_name + "/received", "api_key": api_key,
    "chunk_size": 1048576, "rate_limit": 0, "cleanup_enabled": False, "retention_days": 30,
})


def run_and_wait():
    _, _, run = source.call("POST", "/api/v1/admin/data-exchange/jobs/%d/run" % job["id"], {})
    deadline = time.time() + 90
    while time.time() < deadline:
        _, _, current = source.call("GET", "/api/v1/admin/data-exchange/runs/%d" % run["id"])
        if current["status"] in ("succeeded", "partial", "failed", "canceled"):
            break
        time.sleep(0.5)
    else:
        raise RuntimeError("归集执行超时")
    _, _, items = source.call("GET", "/api/v1/admin/data-exchange/runs/%d/items" % run["id"])
    return current, items["items"]


first, first_items = run_and_wait()
if first["status"] != "succeeded" or len(first_items) != 1 or not first_items[0]["verified"]:
    raise RuntimeError({"run": first, "items": first_items})
first_path = first_items[0]["target_path"]
total, first_digest = target_client.download_hash(first_path)
if total != len(content) or first_digest != hashlib.sha256(content).hexdigest():
    raise RuntimeError("归档首版本内容不一致")
hash_status, hash_headers, hash_body = target_client.call(
    "GET", "/api/v1/fs/hash?path=" + quote(first_path, safe="")
)
if hash_status != 200 or hash_headers.get("Cache-Control") != "no-store" or hash_body["sha256"] != first_digest:
    raise RuntimeError({"status": hash_status, "cache": hash_headers.get("Cache-Control"), "hash": hash_body})

second, second_items = run_and_wait()
if second["status"] != "succeeded" or len(second_items) != 1 or second_items[0]["target_path"] != first_path:
    raise RuntimeError({"run": second, "items": second_items})

changed = content + b"changed\n"
upload_body(changed)
third, third_items = run_and_wait()
if third["status"] != "succeeded" or len(third_items) != 1 or third_items[0]["target_path"] == first_path:
    raise RuntimeError({"run": third, "items": third_items})
_, changed_digest = target_client.download_hash(third_items[0]["target_path"])
if changed_digest != hashlib.sha256(changed).hexdigest():
    raise RuntimeError("归档新版本内容不一致")

evidence = {
    "passed": True, "job_id": job["id"], "runs": [first["id"], second["id"], third["id"]],
    "source_path": path, "first_target": first_path, "changed_target": third_items[0]["target_path"],
    "first_sha256": first_digest, "changed_sha256": changed_digest,
    "hash_endpoint_no_store": True,
    "unchanged_reused": True, "changed_new_version": True,
    "source_preserved": all(item["status"] != "deleted" for item in third_items),
}
Path(".runtime/k3s/dataexchange-evidence.json").write_text(json.dumps(evidence, ensure_ascii=False, indent=2) + "\n")
print(json.dumps(evidence, ensure_ascii=False, indent=2))
