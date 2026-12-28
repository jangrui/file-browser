import { useEffect, useMemo, useRef } from 'react';
import { Alert, Button, Result, Tag } from 'antd';
import { useNavigate, useParams } from 'react-router-dom';
import { PageHeading } from '../components/Common';
import { AppIcon, type IconName } from '../components/ui/AppIcon';
import { useSession } from '../store/session';
import { formatDate, safeText } from '../utils';
import { AppearancePanel, BrandingPanel } from './BrandingAdmin';
import DataExchangePanel from './admin/DataExchangePanel';
import { AdminResourcePanel } from './admin/common';
import {
  AuditPanel,
  ClusterPanel,
  EventsPanel,
  ImapPanel,
  QuotaPanel,
  SecurityPanel,
  SettingsPanel,
} from './admin/panels';

type SectionKey =
  | 'overview'
  | 'appearance'
  | 'branding'
  | 'users'
  | 'groups'
  | 'storages'
  | 'mounts'
  | 'settings'
  | 'security'
  | 'audit'
  | 'oidc'
  | 'events'
  | 'data-exchange'
  | 'cluster'
  | 'quota'
  | 'imap';

const navItems: Array<{ key: SectionKey; label: string; icon: IconName; group: string }> = [
  { key: 'overview', label: '总览', icon: 'home', group: '平台' },
  { key: 'users', label: '用户', icon: 'user', group: '身份与空间' },
  { key: 'groups', label: '用户组', icon: 'team', group: '身份与空间' },
  { key: 'storages', label: '存储', icon: 'storage', group: '身份与空间' },
  { key: 'mounts', label: '挂载', icon: 'mount', group: '身份与空间' },
  { key: 'appearance', label: '外观', icon: 'eye', group: '平台' },
  { key: 'branding', label: '品牌', icon: 'fileImage', group: '平台' },
  { key: 'settings', label: '平台设置', icon: 'settings', group: '平台' },
  { key: 'security', label: '安全策略', icon: 'account', group: '安全与认证' },
  { key: 'audit', label: '审计日志', icon: 'audit', group: '安全与认证' },
  { key: 'oidc', label: 'OIDC', icon: 'key', group: '安全与认证' },
  { key: 'events', label: '事件规则', icon: 'events', group: '自动化' },
  { key: 'data-exchange', label: '数据归集', icon: 'exchange', group: '自动化' },
  { key: 'imap', label: '邮件入库', icon: 'mail', group: '自动化' },
  { key: 'cluster', label: '集群', icon: 'cluster', group: '运行状态' },
  { key: 'quota', label: '配额', icon: 'quota', group: '运行状态' },
];

const validSections = new Set<string>(navItems.map((item) => item.key));

export default function AdminPage() {
  const navigate = useNavigate();
  const { section: rawSection } = useParams<{ section?: string }>();
  const { me } = useSession();

  const section: SectionKey = rawSection && validSections.has(rawSection)
    ? (rawSection as SectionKey)
    : 'overview';

  function selectSection(next: SectionKey) {
    navigate(next === 'overview' ? '/admin' : `/admin/${next}`);
  }

  const navRef = useRef<HTMLElement>(null);
  // 导航比视口高时，让当前项保持可见。
  useEffect(() => {
    navRef.current?.querySelector('button.active')?.scrollIntoView({ block: 'nearest' });
  }, [section]);

  const grouped = useMemo(() => {
    const groups = new Map<string, typeof navItems>();
    for (const item of navItems) {
      const list = groups.get(item.group) || [];
      list.push(item);
      groups.set(item.group, list);
    }
    return [...groups.entries()];
  }, []);

  if (me?.user.role !== 'admin') {
    return (
      <Result
        status="403"
        title="需要系统管理员权限"
        subTitle="当前账号不能访问管理接口。前端不会绕过角色或功能开关。"
        extra={<Button onClick={() => navigate('/files')}>返回文件空间</Button>}
      />
    );
  }

  return (
    <div className="page-body admin-page fb-page-enter">
      <PageHeading
        title="系统管理"
        description="管理身份、存储、外观、安全与自动化。"
      />
      <div className="admin-layout">
        <nav ref={navRef} className="admin-nav" aria-label="管理功能">
          {grouped.map(([group, items]) => (
            <div className="admin-nav-group" key={group}>
              <span>{group}</span>
              {items.map((item) => (
                <button
                  key={item.key}
                  type="button"
                  className={section === item.key ? 'active' : undefined}
                  onClick={() => selectSection(item.key)}
                >
                  <AppIcon name={item.icon} size="sm" />
                  <span>{item.label}</span>
                </button>
              ))}
            </div>
          ))}
        </nav>
        <section className="admin-content content-card" aria-live="polite">
          {section === 'appearance' ? <AppearancePanel /> : null}
          {section === 'branding' ? <BrandingPanel /> : null}
          {section === 'overview' ? <OverviewPanel onNavigate={selectSection} /> : null}
          {section === 'users' ? (
            <AdminResourcePanel
              resource="users"
              title="用户"
              description="创建账号，维护角色、状态、UID/GID、配额、权限与组成员关系。"
              eyebrow="IDENTITY"
              fields={[
                { key: 'username', label: '用户名', required: true, createOnly: true, placeholder: 'username' },
                { key: 'password', label: '登录密码', kind: 'password', help: '编辑时留空表示不修改密码' },
                { key: 'display_name', label: '显示名称' },
                { key: 'email', label: '邮箱' },
                {
                  key: 'role',
                  label: '角色',
                  kind: 'select',
                  initial: 'user',
                  options: [{ value: 'user', label: '普通用户' }, { value: 'admin', label: '管理员' }],
                },
                {
                  key: 'status',
                  label: '状态',
                  kind: 'select',
                  initial: 'active',
                  options: [{ value: 'active', label: '启用' }, { value: 'disabled', label: '禁用' }],
                },
                { key: 'uid', label: 'UID', kind: 'number', min: 0, precision: 0 },
                { key: 'gid', label: 'GID', kind: 'number', min: 0, precision: 0 },
                { key: 'primary_group_id', label: '主用户组 ID', kind: 'number', min: 1, precision: 0 },
                { key: 'quota_bytes', label: '空间额度（字节）', kind: 'number', min: -1, precision: 0 },
                { key: 'quota_files', label: '文件数额度', kind: 'number', min: -1, precision: 0 },
                { key: 'permissions', label: '权限位', placeholder: '* 或 list,download,upload', help: '留空继承服务端默认权限' },
                { key: 'description', label: '说明', kind: 'textarea', wide: true },
                { key: 'group_ids', label: '用户组 ID', kind: 'number-list', wide: true, help: '用逗号分隔；编辑时会覆盖成员关系' },
              ]}
              columns={[
                { key: 'username', label: '用户名', width: 160 },
                { key: 'display_name', label: '显示名称', width: 150 },
                { key: 'email', label: '邮箱', width: 220 },
                { key: 'role', label: '角色', width: 100 },
                { key: 'status', label: '状态', width: 100 },
                { key: 'quota_bytes', label: '空间额度', width: 130 },
                { key: 'updated_at', label: '更新时间', width: 170 },
              ]}
            />
          ) : null}
          {section === 'groups' ? (
            <AdminResourcePanel
              resource="groups"
              title="用户组"
              description="维护用户组 GID、配额、说明与成员。组路径权限仍由挂载授权和用户权限共同决定。"
              eyebrow="COLLABORATION"
              fields={[
                { key: 'name', label: '组名', required: true, createOnly: true, placeholder: 'atmos' },
                { key: 'display_name', label: '显示名称' },
                { key: 'gid', label: 'GID', kind: 'number', min: 0, precision: 0 },
                { key: 'quota_bytes', label: '空间额度（字节）', kind: 'number', min: 0, precision: 0 },
                { key: 'quota_files', label: '文件数额度', kind: 'number', min: 0, precision: 0 },
                { key: 'description', label: '说明', kind: 'textarea', wide: true },
                { key: 'member_ids', label: '成员用户 ID', kind: 'number-list', wide: true, help: '用逗号分隔；编辑时会覆盖成员关系' },
              ]}
              columns={[
                { key: 'name', label: '组名', width: 150 },
                { key: 'display_name', label: '显示名称', width: 160 },
                { key: 'gid', label: 'GID', width: 100 },
                { key: 'quota_bytes', label: '空间额度', width: 130 },
                { key: 'quota_files', label: '文件额度', width: 120 },
                { key: 'updated_at', label: '更新时间', width: 170 },
              ]}
            />
          ) : null}
          {section === 'storages' ? (
            <AdminResourcePanel
              resource="storages"
              title="存储"
              description="配置本地、S3 或已注册后端。敏感凭据只写不读，编辑时保留后端返回的安全引用。"
              eyebrow="STORAGE BACKENDS"
              help="local 类型的 config.root 必须是服务端绝对路径。S3/NFS 字段以对应后端实现和配置文档为准。"
              fields={[
                { key: 'name', label: '名称', required: true },
                { key: 'type', label: '类型', required: true, initial: 'local', placeholder: 'local / s3 / nfs' },
                { key: 'config', label: '配置 JSON', kind: 'json', required: true, initial: { root: '/srv/filebrowser' }, wide: true },
                { key: 'is_primary', label: '主存储', kind: 'switch', initial: false },
                { key: 'enabled', label: '启用', kind: 'switch', initial: true },
                { key: 'owner_id', label: '用户私有存储所有者 ID', kind: 'number', min: 1, precision: 0 },
              ]}
              columns={[
                { key: 'name', label: '名称', width: 160 },
                { key: 'type', label: '类型', width: 110 },
                { key: 'is_primary', label: '主存储', width: 100 },
                { key: 'enabled', label: '启用', width: 100 },
                { key: 'owner_id', label: '所有者 ID', width: 110 },
                { key: 'updated_at', label: '更新时间', width: 170 },
              ]}
            />
          ) : null}
          {section === 'mounts' ? (
            <AdminResourcePanel
              resource="mounts"
              title="挂载"
              description="把存储路径映射为个人、用户组、公共、数据集或自定义虚拟空间。"
              eyebrow="VIRTUAL FILESYSTEM"
              help="key 只能包含单段名称；path_template 是存储后端内的安全相对路径；修改会触发 VFS 配置热重载。"
              fields={[
                { key: 'key', label: '挂载 key', required: true, createOnly: true, placeholder: 'home' },
                {
                  key: 'kind',
                  label: '类型',
                  kind: 'select',
                  initial: 'custom',
                  options: [
                    { value: 'home', label: '个人空间' },
                    { value: 'group', label: '用户组' },
                    { value: 'public', label: '公共空间' },
                    { value: 'dataset', label: '数据集' },
                    { value: 'custom', label: '自定义' },
                  ],
                },
                { key: 'name', label: '显示名称' },
                { key: 'storage_id', label: '存储 ID', kind: 'number', required: true, min: 1, precision: 0 },
                { key: 'path_template', label: '后端路径模板', required: true, placeholder: 'home/{username}' },
                { key: 'read_only', label: '只读', kind: 'switch', initial: false },
                { key: 'require_grant', label: '需要授权', kind: 'switch', initial: true },
                { key: 'auto_create', label: '自动创建', kind: 'switch', initial: true },
                { key: 'enabled', label: '启用', kind: 'switch', initial: true },
                { key: 'sort_order', label: '排序', kind: 'number', precision: 0 },
                { key: 'grants', label: '授权 JSON', kind: 'json', initial: [], wide: true, help: '例如 [{"type":"group","id":1,"read_only":false}]' },
                { key: 'description', label: '说明', kind: 'textarea', wide: true },
              ]}
              columns={[
                { key: 'key', label: 'Key', width: 120 },
                { key: 'name', label: '名称', width: 150 },
                { key: 'kind', label: '类型', width: 110 },
                { key: 'storage_id', label: '存储 ID', width: 100 },
                { key: 'path_template', label: '路径模板', width: 230 },
                { key: 'read_only', label: '只读', width: 90 },
                { key: 'enabled', label: '启用', width: 90 },
              ]}
            />
          ) : null}
          {section === 'settings' ? <SettingsPanel /> : null}
          {section === 'security' ? <SecurityPanel /> : null}
          {section === 'audit' ? <AuditPanel /> : null}
          {section === 'oidc' ? (
            <AdminResourcePanel
              resource="oidc/providers"
              title="OIDC 提供方"
              description="管理单点登录提供方、声明映射、PKCE 与 JIT 自动开户。以 OIDC 模块原始字段提交。"
              eyebrow="SINGLE SIGN-ON"
              help="client_secret 等敏感字段可能由后端脱敏。修改提供方前请确认回调和退出地址已在身份平台登记。"
              fields={[
                { key: 'name', label: '提供方标识', required: true, createOnly: true, placeholder: 'oidc-sso' },
                { key: 'display_name', label: '登录按钮名称', required: true },
                { key: 'icon', label: '图标 URL' },
                { key: 'issuer', label: 'Issuer', required: true, wide: true },
                { key: 'client_id', label: 'Client ID', required: true, wide: true },
                { key: 'client_secret', label: 'Client Secret', kind: 'password', help: '留空表示不修改现有密钥' },
                { key: 'scopes', label: 'Scopes', kind: 'text-list', initial: ['openid', 'profile', 'email'] },
                { key: 'redirect_url', label: '回调 URL', wide: true },
                { key: 'end_session_endpoint', label: '退出端点', wide: true },
                { key: 'prompt', label: 'Prompt', placeholder: 'select_account / login / consent' },
                { key: 'max_age', label: 'Max Age（秒）', kind: 'number', min: 0, precision: 0 },
                { key: 'enabled', label: '启用', kind: 'switch', initial: true },
                { key: 'auto_create', label: 'JIT 自动开户', kind: 'switch', initial: true },
                { key: 'create_groups', label: '自动创建用户组', kind: 'switch', initial: true },
                { key: 'require_email_verified', label: '要求邮箱已验证', kind: 'switch', initial: true },
                { key: 'allow_insecure_http', label: '允许内网 HTTP（仅验证环境）', kind: 'switch', initial: false, help: '仅支持私有 IP 字面量；正式部署请使用 HTTPS。' },
                { key: 'allow_admin_role', label: '允许映射管理员角色', kind: 'switch', initial: false },
                { key: 'admin_role_values', label: '管理员角色值', kind: 'text-list' },
                { key: 'allowed_groups', label: '允许登录的组', kind: 'text-list', wide: true },
                { key: 'group_mappings', label: '组映射 JSON', kind: 'json', initial: {}, wide: true, help: '外部组值到平台组名的对象映射' },
                ...[
                  ['username_claim', '用户名声明'],
                  ['email_claim', '邮箱声明'],
                  ['email_verified_claim', '邮箱验证声明'],
                  ['display_name_claim', '显示名称声明'],
                  ['uid_claim', 'UID 声明'],
                  ['gid_claim', 'GID 声明'],
                  ['groups_claim', '组声明'],
                  ['role_claim', '角色声明'],
                  ['quota_claim', '配额声明'],
                ].map(([key, label]) => ({ key, label, placeholder: key })),
              ]}
              columns={[
                { key: 'name', label: '提供方', width: 150 },
                { key: 'display_name', label: '按钮名称', width: 150 },
                { key: 'issuer', label: 'Issuer', width: 280 },
                { key: 'client_id', label: 'Client ID', width: 190 },
                { key: 'client_secret_set', label: '密钥', width: 90 },
                { key: 'enabled', label: '启用', width: 90 },
                { key: 'login_url', label: '登录入口', width: 190 },
              ]}
            />
          ) : null}
          {section === 'events' ? <EventsPanel /> : null}
          {section === 'data-exchange' ? <DataExchangePanel /> : null}
          {section === 'cluster' ? <ClusterPanel /> : null}
          {section === 'quota' ? <QuotaPanel /> : null}
          {section === 'imap' ? <ImapPanel /> : null}
        </section>
      </div>
    </div>
  );
}

function OverviewPanel({ onNavigate }: { onNavigate: (section: SectionKey) => void }) {
  const { me, info } = useSession();
  const features = info?.features || {};
  const enabledFeatures = Object.entries(features).filter(([, value]) => value !== false && value !== null);
  const featureLabels: Record<string, string> = {
    apikey: 'API Key', audit: '审计', cluster: '集群', dataexchange: '数据归集', httpapi: '文件接口', imap: '邮件入库', mfa: '两步验证',
    oidc: '统一认证', quota: '配额', s3fs: 'S3 存储', search: '搜索', security: '安全策略', sftp: 'SFTP',
    share: '分享', tasks: '后台任务', trash: '回收站', tus: '断点续传', webdav: 'WebDAV', wopi: '在线文档', sftp_addr: 'SFTP 地址',
  };

  return (
    <div>
      <div className="admin-overview-head">
        <div>
          <span className="page-eyebrow">OPERATIONS OVERVIEW</span>
          <h2>平台运行入口</h2>
          <p>以当前管理员身份查看配置。状态和功能项直接来自系统信息。</p>
        </div>
        <div className="admin-identity">
          <strong>{me?.user.display_name || me?.user.username}</strong>
          <span>{me?.user.email || '未设置邮箱'}</span>
          <small>角色 admin · 会话至 {formatDate(me?.expires_at)}</small>
        </div>
      </div>
      {info ? null : (
        <Alert type="warning" showIcon message="系统信息尚未返回" description="功能开关和版本状态无法确认；各管理页面仍会单独报告接口错误。" />
      )}
      <div className="admin-quick-grid">
        <QuickAction icon="user" title="身份与用户组" copy="账号、成员、配额与权限" onClick={() => onNavigate('users')} />
        <QuickAction icon="mount" title="存储与挂载" copy="后端、路径模板与虚拟空间" onClick={() => onNavigate('mounts')} />
        <QuickAction icon="lock" title="安全与审计" copy="封禁、IP 规则与跨协议事件" onClick={() => onNavigate('security')} />
        <QuickAction icon="events" title="事件自动化" copy="触发器、条件、动作与运行记录" onClick={() => onNavigate('events')} />
        <QuickAction icon="mail" title="IMAP 入库" copy="安全邮箱轮询与附件解析" onClick={() => onNavigate('imap')} />
        <QuickAction icon="cluster" title="容量与集群" copy="心跳、锁、配额与重算" onClick={() => onNavigate('cluster')} />
      </div>
      <div className="feature-strip">
        <div>
          <span>可用能力</span>
          <strong>{enabledFeatures.length} 项已启用</strong>
        </div>
        <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6 }}>
          {Object.entries(features).map(([key, value]) => (
            <Tag key={key} color={value === false ? 'default' : 'green'} title={typeof value === 'object' ? '已启用，详细状态见对应管理页' : safeText(value)}>
              {featureLabels[key] || key}{value === false ? ' · 未启用' : ''}
            </Tag>
          ))}
          {!Object.keys(features).length ? <Tag>功能列表未返回</Tag> : null}
        </div>
      </div>
    </div>
  );
}

function QuickAction({
  icon,
  title,
  copy,
  onClick,
}: {
  icon: IconName;
  title: string;
  copy: string;
  onClick: () => void;
}) {
  return (
    <button type="button" className="admin-quick-action" onClick={onClick}>
      <span className="admin-quick-icon"><AppIcon name={icon} size="lg" /></span>
      <span>
        <strong>{title}</strong>
        <small>{copy}</small>
      </span>
    </button>
  );
}
