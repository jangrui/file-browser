#!/usr/bin/env python3
"""测试实际应用镜像、HTTP 文件流程及容器内 POSIX 属主；自动清理临时容器。"""
import json
import os
import secrets
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

image=os.environ.get("FB_TEST_IMAGE","file-browser:local")
container="filebrowser-test-app-"+secrets.token_hex(4)
admin_password=secrets.token_urlsafe(32)
member_password=secrets.token_urlsafe(32)
env=os.environ.copy()
env.update(FB_ADMIN_USERNAME="admin",FB_ADMIN_PASSWORD=admin_password,FB_DATA_DIR="/state",FB_STORAGE_ROOT="/data",FB_UPLOAD_TEMP_DIR="/uploads",FB_FS_CHOWN="on")
started=False
try:
    subprocess.run(["docker","run","-d","--rm","--name",container,"-p","127.0.0.1::8080","--tmpfs","/state:rw,mode=0750","--tmpfs","/data:rw,mode=0750","--tmpfs","/uploads:rw,mode=0750","-e","FB_ADMIN_USERNAME","-e","FB_ADMIN_PASSWORD","-e","FB_DATA_DIR","-e","FB_STORAGE_ROOT","-e","FB_UPLOAD_TEMP_DIR","-e","FB_FS_CHOWN",image,"serve"],env=env,check=True,stdout=subprocess.DEVNULL)
    started=True
    info=json.loads(subprocess.check_output(["docker","inspect",container]))[0]
    port=info["NetworkSettings"]["Ports"]["8080/tcp"][0]["HostPort"]
    base=f"http://127.0.0.1:{port}"
    deadline=time.monotonic()+45
    while True:
        try:
            with urllib.request.urlopen(base+"/healthz",timeout=2) as response:
                if response.status==200:break
        except (OSError,urllib.error.URLError):pass
        if time.monotonic()>deadline:raise RuntimeError("应用镜像启动超时")
        time.sleep(.25)
    def api(method,path,payload=None,token="",headers=None):
        data=None if payload is None else json.dumps(payload).encode()
        request=urllib.request.Request(base+"/api/v1"+path,data=data,method=method,headers={"Content-Type":"application/json","X-Requested-With":"XMLHttpRequest"})
        if token:request.add_header("Authorization","Bearer "+token)
        for key,value in (headers or {}).items():request.add_header(key,value)
        with urllib.request.urlopen(request,timeout=10) as response:
            body=response.read()
            return json.loads(body) if body and "application/json" in response.headers.get("Content-Type","") else body
    admin=api("POST","/auth/login",{"username":"admin","password":admin_password})["token"]
    group=api("POST","/admin/groups",{"name":"team","gid":20001},admin)
    user=api("POST","/admin/users",{"username":"member","password":member_password,"uid":10001,"gid":10001,"group_ids":[group["id"]]},admin)
    member=api("POST","/auth/login",{"username":user["username"],"password":member_password})["token"]
    home="/home/"+user["username"]
    api("POST","/fs/mkdir",{"path":home+"/work"},member)
    filename=home+"/work/record.txt"
    api("POST","/fs/touch",{"path":filename},member)
    endpoint="/fs/content?"+urllib.parse.urlencode({"path":filename})
    before=api("GET",endpoint,token=member)
    api("PUT",endpoint,{"content":"container verification"},member,{"If-Match":before["etag"]})
    if api("GET",endpoint,token=member)["content"]!="container verification":raise RuntimeError("镜像内文件读写不一致")
    shared="/groups/"+group["name"]+"/shared"
    api("POST","/fs/mkdir",{"path":shared},member)
    api("POST","/fs/touch",{"path":shared+"/team.txt"},member)
    def stat(path):
        return subprocess.check_output(["docker","exec",container,"stat","-c","%u:%g:%a",path],text=True).strip()
    home_file=stat("/data/home/"+user["username"]+"/work/record.txt")
    group_dir=stat("/data/groups/"+group["name"]+"/shared")
    group_file=stat("/data/groups/"+group["name"]+"/shared/team.txt")
    if home_file!="10001:10001:640":raise RuntimeError("个人文件属主或权限不符: "+home_file)
    if group_dir!="10001:20001:2770":raise RuntimeError("组目录属主或权限不符: "+group_dir)
    if group_file!="10001:20001:660":raise RuntimeError("组文件属主或权限不符: "+group_file)
    print("镜像端到端通过：登录、用户/组配置、文本保存读取、UID/GID 和组协作权限。")
    print("个人文件 "+home_file+"；组目录 "+group_dir+"；组文件 "+group_file)
except Exception as error:
    print("镜像测试失败: "+str(error),file=sys.stderr)
    raise
finally:
    if started:subprocess.run(["docker","rm","-f",container],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
