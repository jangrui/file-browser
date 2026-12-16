#!/usr/bin/env python3
"""为 K3s 验证实例配置独立的 authentik OIDC 应用，不修改已有应用或身份。"""

import argparse
import json
import os
from pathlib import Path
import subprocess


REMOTE_SETUP = r'''
import json, sys
from django.db import transaction
from authentik.core.models import Application, Group, User
from authentik.crypto.models import CertificateKeyPair
from authentik.flows.models import Flow
from authentik.policies.models import PolicyBinding
from authentik.providers.oauth2.models import (
    OAuth2Provider, ScopeMapping, RedirectURI, RedirectURIMatchingMode,
    GrantType,
)

config = json.loads(sys.stdin.readline())
marker = "filebrowser-test"
with transaction.atomic():
    app = Application.objects.filter(slug=config["slug"]).first()
    if app and app.meta_publisher != marker:
        raise RuntimeError("拒绝覆盖不属于本验证环境的应用")
    group, created = Group.objects.get_or_create(name=marker + "-group")
    if not created and group.attributes.get("managed_by") != marker:
        raise RuntimeError("拒绝覆盖已有用户组")
    group.attributes = {"managed_by": marker, "gid": config.get("test_group_gid", 32003)}
    group.save()
    for entry in config["test_users"]:
        user, created = User.objects.get_or_create(username=entry["username"], defaults={"name": entry["username"], "path": "filebrowser-test"})
        if not created and user.attributes.get("managed_by") != marker:
            raise RuntimeError("拒绝覆盖已有用户")
        user.name = entry["username"]
        user.email = entry["username"] + "@filebrowser.invalid"
        user.is_active = True
        user.attributes = {"managed_by": marker, "uid": entry["uid"], "gid": entry["gid"]}
        if not user.check_password(entry["password"]):
            user.set_password(entry["password"])
        user.save()
        user.groups.add(group)
    mapping, _ = ScopeMapping.objects.update_or_create(name=marker + "-identity", defaults={
        "scope_name": "filebrowser",
        "description": "文件服务的数字 UID/GID 和用户组",
        "expression": 'return {"uid": request.user.attributes.get("uid"), "gid": request.user.attributes.get("gid"), "groups": list(request.user.groups.filter(name="filebrowser-test-group").values_list("name", flat=True))}',
    })
    provider = app.provider if app else None
    if provider is None:
        provider = OAuth2Provider(name=marker)
    provider.authentication_flow = Flow.objects.get(slug="default-authentication-flow")
    provider.authorization_flow = Flow.objects.get(slug="default-provider-authorization-implicit-consent")
    provider.invalidation_flow = Flow.objects.get(slug="default-provider-invalidation-flow")
    provider.client_type = "confidential"
    provider.client_id = config["client_id"]
    provider.client_secret = config["client_secret"]
    provider.grant_types = [GrantType.AUTHORIZATION_CODE, GrantType.REFRESH_TOKEN]
    provider.include_claims_in_id_token = True
    provider.signing_key = CertificateKeyPair.objects.get(name="authentik Internal JWT Certificate")
    provider.redirect_uris = [RedirectURI(RedirectURIMatchingMode.STRICT, config["app_url"] + "/api/v1/auth/oidc/authentik/callback")]
    provider.save()
    provider.property_mappings.set(list(ScopeMapping.objects.filter(scope_name__in=["openid", "email", "profile"])) + [mapping])
    if app is None:
        app = Application(slug=config["slug"])
    app.name = "文件工作台（K3s 验证）"
    app.provider = provider
    app.meta_launch_url = config["app_url"]
    app.meta_publisher = marker
    app.meta_description = "独立验证实例，仅允许验证用户组登录"
    app.save()
    PolicyBinding.objects.get_or_create(target=app, group=group, defaults={"order": 0, "enabled": True})
print("FB_RESULT " + json.dumps({"slug": app.slug, "provider": provider.pk, "group": group.name, "users": [u["username"] for u in config["test_users"]]}, ensure_ascii=False))
'''


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--credentials", type=Path, default=Path(".runtime/k3s/credentials.json"))
    parser.add_argument("--app-url", required=True)
    parser.add_argument("--namespace", default="authentik")
    parser.add_argument("--deployment", default="authentik-server")
    args = parser.parse_args()
    credentials = json.loads(args.credentials.read_text())
    payload = {
        "slug": "filebrowser-test",
        "app_url": args.app_url.rstrip("/"),
        **credentials["oidc"],
        "test_users": credentials["test_users"],
    }
    result = subprocess.run(
        ["kubectl", "-n", args.namespace, "exec", "-i", "deployment/" + args.deployment,
         "--", "env", "AUTHENTIK_LOG_LEVEL=error", "ak", "shell", "-c", REMOTE_SETUP],
        input=json.dumps(payload) + "\n", text=True, capture_output=True, timeout=90,
    )
    for line in result.stdout.splitlines():
        if line.startswith("FB_RESULT "):
            print(line.removeprefix("FB_RESULT "))
    if result.returncode:
        log = args.credentials.parent / "authentik-setup.log"
        fd = os.open(log, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as handle:
            handle.write(result.stdout + "\n" + result.stderr)
        raise SystemExit(f"authentik 配置失败，诊断保存在仅本人可读的 {log}")


if __name__ == "__main__":
    main()
