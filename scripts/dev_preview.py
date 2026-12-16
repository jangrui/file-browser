#!/usr/bin/env python3
"""启动本机开发预览，SQLite 状态放到同步目录之外。"""
from pathlib import Path
import hashlib
import json
import os
import secrets
import sys

root=Path(__file__).resolve().parents[1]
base=root/".runtime"/"preview"
base.mkdir(parents=True,exist_ok=True,mode=0o700)
runtime_file=base/"runtime.json"
if runtime_file.exists():
    state=Path(json.loads(runtime_file.read_text())["state_dir"])
else:
    state_root=Path.home()/"Library"/"Application Support" if sys.platform=="darwin" else Path(os.environ.get("XDG_STATE_HOME",Path.home()/".local"/"state"))
    identity=hashlib.sha256(str(root).encode()).hexdigest()[:12]
    state=state_root/"FileBrowser"/"dev"/identity/"state"
    runtime_file.write_text(json.dumps({"state_dir":str(state)},ensure_ascii=False,indent=2)+"\n")
state.mkdir(parents=True,exist_ok=True,mode=0o700)
credential_file=base/"credentials.json"
if credential_file.exists():
    credential=json.loads(credential_file.read_text())
else:
    credential={"username":"admin","password":secrets.token_urlsafe(24),"url":"http://127.0.0.1:8480"}
    credential_file.write_text(json.dumps(credential,ensure_ascii=False,indent=2)+"\n")
    credential_file.chmod(0o600)
binary=root/"bin"/"filebrowser"
if not binary.exists():
    raise SystemExit("请先执行 make build")
env=os.environ.copy()
env.update(FB_ADMIN_USERNAME=credential["username"],FB_ADMIN_PASSWORD=credential["password"],FB_SFTP_ENABLED="true",FB_SFTP_LISTEN="127.0.0.1:8422",FB_WEBDAV_ENABLED="true",FB_SERVER_HTTP_BASE_URL=credential["url"],FB_SERVER_HTTP_COOKIE_SECURE="auto")
args=[str(binary),"serve","--data-dir",str(state),"--storage-root",str(base/"files"),"--listen","127.0.0.1:8480"]
print("本地预览: "+credential["url"],flush=True)
print("开发账号文件: "+str(credential_file),flush=True)
os.chdir(root)
os.execve(str(binary),args,env)
