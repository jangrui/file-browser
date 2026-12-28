import { useMemo, useState } from 'react';
import {
  App as AntApp,
  Alert,
  Button,
  Card,
  Descriptions,
  Divider,
  Form,
  Grid,
  Input,
  InputNumber,
  Modal,
  Progress,
  Segmented,
  Select,
  Space,
  Statistic,
  Switch,
  Table,
  Tabs,
  Tag,
  Tooltip,
} from 'antd';
import type { TableColumnsType } from 'antd';
import { api, expectList } from '../api/client';
import { EmptyBlock, ErrorBlock, LoadingBlock, PageHeading } from '../components/Common';
import { AppIcon } from '../components/ui/AppIcon';
import { CopyButton } from '../components/ui/CopyButton';
import { useAsyncResource } from '../hooks/useAsyncResource';
import { useFeedback } from '../hooks/useFeedback';
import { usePreferences, type ThemeMode } from '../store/preferences';
import { useSession } from '../store/session';
import type { JsonRecord } from '../types';
import { formatBytes, formatDate, keyOf, safeText } from '../utils';
import '../styles/pages-account.css';

interface ApiKeyRow extends JsonRecord {
  id: string;
  name?: string;
  prefix?: string;
  permissions?: string;
  scopes?: string[] | string;
  expires_at?: string | null;
  last_used_at?: string | null;
  created_at?: string;
}

interface SshKeyRow extends JsonRecord {
  id: string;
  name?: string;
  public_key?: string;
  fingerprint?: string;
  last_used_at?: string | null;
  created_at?: string;
}

interface QuotaEntry {
  key?: string;
  kind?: string;
  subject_id?: number;
  name?: string;
  display_name?: string;
  bytes?: number;
  files?: number;
  dirs?: number;
  quota_bytes?: number;
  quota_files?: number;
  stale?: boolean;
  updated_at?: string;
}

interface QuotaResponse {
  user?: QuotaEntry;
  groups?: QuotaEntry[];
  stale?: boolean;
  limitations?: string[];
}

interface SetupResult extends JsonRecord {
  secret?: string;
  otpauth_url?: string;
  issuer?: string;
  account?: string;
}

interface ApiKeyFormValues {
  name: string;
  scope: 'read' | 'write';
  expires_in_days?: number;
}

function asRecord(value: unknown): JsonRecord {
  return value && typeof value === 'object' && !Array.isArray(value) ? (value as JsonRecord) : {};
}

function apiKeyId(row: ApiKeyRow): string {
  return String(row.id || row.key || keyOf(row));
}

function sshKeyId(row: SshKeyRow): string {
  return String(row.id || keyOf(row));
}

function quotaPercent(kind: 'bytes' | 'files', entry?: QuotaEntry): number | null {
  if (!entry) return null;
  const used = Number(kind === 'bytes' ? entry.bytes : entry.files) || 0;
  const limit = Number(kind === 'bytes' ? entry.quota_bytes : entry.quota_files) || 0;
  if (limit <= 0) return null;
  return Math.min(100, Math.round((used / limit) * 100));
}

export default function AccountPage() {
  const feedback = useFeedback();
  const { me, info } = useSession();
  const { modal } = AntApp.useApp();
  const [activeTab, setActiveTab] = useState('overview');
  // 窄屏表格不做横向滚动：次要列并到名称下方。
  const compact = Grid.useBreakpoint().md === false;

  const themeMode = usePreferences((state) => state.themeMode);
  const setThemeMode = usePreferences((state) => state.setThemeMode);
  const reducedMotion = usePreferences((state) => state.reducedMotion);
  const setReducedMotion = usePreferences((state) => state.setReducedMotion);
  const resetMountOrder = usePreferences((state) => state.resetMountOrder);

  const quotaRes = useAsyncResource<QuotaResponse | null>(
    async () => asRecord(await api.quota()) as QuotaResponse,
    { initialData: null },
  );

  const apiKeyRes = useAsyncResource<{ items: ApiKeyRow[]; total: number }>(
    async () => {
      const result = await api.apiKeys();
      const list = expectList<ApiKeyRow>(result, 'API Key');
      return { items: list.items.map((item) => ({ ...item, id: apiKeyId(item) })), total: list.total };
    },
    { initialData: { items: [], total: 0 } },
  );

  const sshRes = useAsyncResource<{ items: SshKeyRow[]; total: number }>(
    async () => {
      const result = await api.sshKeys();
      const list = expectList<SshKeyRow>(result, 'SSH 公钥');
      return { items: list.items.map((item) => ({ ...item, id: sshKeyId(item) })), total: list.total };
    },
    { initialData: { items: [], total: 0 } },
  );

  const mfaRes = useAsyncResource<{ enabled: boolean | null; recoveryCount: number; lockedUntil: string | null }>(
    async () => {
      const status = asRecord(await api.mfaStatus());
      return {
        enabled: Boolean(status.enabled),
        recoveryCount: Number(status.recovery_codes || 0),
        lockedUntil: typeof status.locked_until === 'string' ? status.locked_until : null,
      };
    },
    { initialData: { enabled: null, recoveryCount: 0, lockedUntil: null } },
  );

  const [apiKeyModal, setApiKeyModal] = useState(false);
  const [apiKeySaving, setApiKeySaving] = useState(false);
  const [apiKeyForm] = Form.useForm<ApiKeyFormValues>();

  const [sshModal, setSshModal] = useState(false);
  const [sshSaving, setSshSaving] = useState(false);
  const [sshForm] = Form.useForm<{ name: string; public_key: string }>();

  const [passwordForm] = Form.useForm<{ old_password: string; new_password: string; confirm: string }>();
  const [passwordSaving, setPasswordSaving] = useState(false);

  const [mfaSetup, setMfaSetup] = useState<SetupResult | null>(null);
  const [mfaSetupPassword, setMfaSetupPassword] = useState('');
  const [mfaSetupLoading, setMfaSetupLoading] = useState(false);
  const [mfaEnableCode, setMfaEnableCode] = useState('');
  const [mfaEnabling, setMfaEnabling] = useState(false);
  const [mfaReconfigureOpen, setMfaReconfigureOpen] = useState(false);
  const [mfaCurrentPassword, setMfaCurrentPassword] = useState('');
  const [mfaCurrentCode, setMfaCurrentCode] = useState('');
  const [mfaDisableOpen, setMfaDisableOpen] = useState(false);
  const [mfaDisableCode, setMfaDisableCode] = useState('');
  const [mfaDisablePassword, setMfaDisablePassword] = useState('');
  const [mfaDisabling, setMfaDisabling] = useState(false);
  const [recoveryCodes, setRecoveryCodes] = useState<string[]>([]);
  const [recoveringCodes, setRecoveringCodes] = useState(false);
  const [recoveryReauthOpen, setRecoveryReauthOpen] = useState(false);
  const [recoveryPassword, setRecoveryPassword] = useState('');
  const [recoveryCode, setRecoveryCode] = useState('');

  const mfaEnabled = mfaRes.data.enabled;
  const mfaRecoveryCount = mfaRes.data.recoveryCount;
  const mfaLockedUntil = mfaRes.data.lockedUntil;

  async function createApiKey() {
    let values: ApiKeyFormValues;
    try {
      values = await apiKeyForm.validateFields();
    } catch {
      return;
    }
    setApiKeySaving(true);
    try {
      const payload: JsonRecord = {
        name: values.name.trim(),
        scope: values.scope,
      };
      if (values.expires_in_days) payload.expires_in = `${values.expires_in_days * 24}h`;
      const result = await api.createApiKey(payload);
      const secretCandidates = ['key', 'token', 'secret', 'api_key', 'plaintext'];
      const secret = secretCandidates
        .map((key) => result[key])
        .find((value): value is string => typeof value === 'string' && value.length > 0) || '';
      setApiKeyModal(false);
      apiKeyForm.resetFields();
      feedback.success('API Key 已创建');
      await apiKeyRes.reload();
      if (secret) {
        modal.warning({
          title: '请立即保存 API Key',
          width: 640,
          content: (
            <div className="one-time-secret">
              <p>API Key 仅在此刻展示。关闭后无法再次获取明文。</p>
              <Input.TextArea value={secret} readOnly autoSize={{ minRows: 2, maxRows: 4 }} />
              <CopyButton text={secret} successMessage="API Key 已复制" label="复制 API Key" />
            </div>
          ),
          okText: '我已保存',
        });
      } else {
        modal.warning({
          title: '创建响应未包含一次性密钥',
          content: '密钥已创建，但系统没有返回可供保存的明文。请撤销后重试；若问题持续，请联系管理员。',
          okText: '关闭',
        });
      }
    } catch (reason) {
      feedback.error(reason, '创建 API Key 失败');
    } finally {
      setApiKeySaving(false);
    }
  }

  function deleteApiKey(row: ApiKeyRow) {
    modal.confirm({
      title: `撤销 API Key“${row.name || row.prefix || row.id}”？`,
      content: '使用该密钥的自动化和客户端将立即失去访问权限。',
      okText: '撤销',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.deleteApiKey(row.id);
          feedback.success('API Key 已撤销');
          await apiKeyRes.reload();
        } catch (reason) {
          feedback.error(reason, '撤销 API Key 失败');
          throw reason;
        }
      },
    });
  }

  async function createSshKey() {
    let values: { name: string; public_key: string };
    try {
      values = await sshForm.validateFields();
    } catch {
      return;
    }
    setSshSaving(true);
    try {
      await api.createSshKey({
        name: values.name.trim(),
        public_key: values.public_key.trim(),
      });
      feedback.success('SSH 公钥已添加');
      setSshModal(false);
      sshForm.resetFields();
      await sshRes.reload();
    } catch (reason) {
      feedback.error(reason, '添加 SSH 公钥失败');
    } finally {
      setSshSaving(false);
    }
  }

  function deleteSshKey(row: SshKeyRow) {
    modal.confirm({
      title: `删除 SSH 公钥“${row.name || row.fingerprint || row.id}”？`,
      content: '使用该公钥的 SFTP 客户端将不能继续认证。',
      okText: '删除',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.deleteSshKey(row.id);
          feedback.success('SSH 公钥已删除');
          await sshRes.reload();
        } catch (reason) {
          feedback.error(reason, '删除 SSH 公钥失败');
          throw reason;
        }
      },
    });
  }

  async function changePassword() {
    let values: { old_password: string; new_password: string; confirm: string };
    try {
      values = await passwordForm.validateFields();
    } catch {
      return;
    }
    if (values.new_password !== values.confirm) {
      feedback.error(new Error('两次输入的新密码不一致'), '密码未修改');
      return;
    }
    setPasswordSaving(true);
    try {
      await api.changePassword({
        old_password: values.old_password,
        new_password: values.new_password,
      });
      passwordForm.resetFields();
      feedback.success('密码已修改，请重新登录');
      window.setTimeout(() => window.location.assign('/login'), 500);
    } catch (reason) {
      feedback.error(reason, '密码修改失败');
    } finally {
      setPasswordSaving(false);
    }
  }

  async function beginMfaSetup() {
    if (mfaEnabled) {
      setMfaReconfigureOpen(true);
      return;
    }
    setMfaSetupLoading(true);
    try {
      const result = await api.mfaSetup();
      setMfaSetup(asRecord(result) as SetupResult);
      mfaRes.setData((prev) => ({ ...prev, enabled: false }));
      setMfaSetupPassword('');
      setMfaEnableCode('');
      setRecoveryCodes([]);
      setActiveTab('mfa');
    } catch (reason) {
      feedback.error(reason, '无法开始两步验证配置');
    } finally {
      setMfaSetupLoading(false);
    }
  }

  async function startMfaReconfigure() {
    if (!mfaCurrentPassword || !mfaCurrentCode.trim()) {
      feedback.error(new Error('请输入当前密码和认证器验证码或恢复码'), '重新验证失败');
      return;
    }
    setMfaSetupLoading(true);
    try {
      const result = await api.mfaSetup({
        password: mfaCurrentPassword,
        code: mfaCurrentCode.trim(),
      });
      setMfaSetup(asRecord(result) as SetupResult);
      setRecoveryCodes([]);
      setMfaReconfigureOpen(false);
      setMfaCurrentPassword('');
      setMfaCurrentCode('');
      setMfaSetupPassword('');
      setMfaEnableCode('');
    } catch (reason) {
      feedback.error(reason, '重新验证失败');
    } finally {
      setMfaSetupLoading(false);
    }
  }

  async function enableMfa() {
    if (!mfaEnableCode.trim()) {
      feedback.error(new Error('请输入认证器生成的动态验证码'), '验证码为空');
      return;
    }
    setMfaEnabling(true);
    try {
      const result = await api.mfaEnable({
        code: mfaEnableCode.trim(),
        password: mfaSetupPassword,
      });
      const response = asRecord(result);
      const codes = Array.isArray(response.recovery_codes)
        ? response.recovery_codes.map(String)
        : Array.isArray(response.codes) ? response.codes.map(String) : [];
      setRecoveryCodes(codes);
      await mfaRes.reload();
      setMfaSetup(null);
      setMfaSetupPassword('');
      setMfaEnableCode('');
      feedback.success('两步验证已启用');
    } catch (reason) {
      feedback.error(reason, '启用两步验证失败');
    } finally {
      setMfaEnabling(false);
    }
  }

  async function disableMfa() {
    setMfaDisabling(true);
    try {
      const payload: JsonRecord = {};
      if (mfaDisableCode.trim()) payload.code = mfaDisableCode.trim();
      if (mfaDisablePassword) payload.password = mfaDisablePassword;
      await api.mfaDisable(payload);
      mfaRes.setData({ enabled: false, recoveryCount: 0, lockedUntil: null });
      setMfaDisableOpen(false);
      setMfaDisableCode('');
      setMfaDisablePassword('');
      feedback.success('两步验证已停用');
    } catch (reason) {
      feedback.error(reason, '停用两步验证失败');
    } finally {
      setMfaDisabling(false);
    }
  }

  async function regenerateRecoveryCodes() {
    if (!recoveryPassword || !recoveryCode.trim()) {
      feedback.error(new Error('请输入当前密码和认证器验证码或恢复码'), '重新验证失败');
      return;
    }
    setRecoveringCodes(true);
    try {
      const result = await api.mfaRecoveryCodes({
        password: recoveryPassword,
        code: recoveryCode.trim(),
      });
      const list = expectList<string>(result, '恢复码');
      const codes = list.items;
      if (!codes.length) throw new Error('未能生成恢复码，请稍后重试');
      setRecoveryCodes(codes);
      setRecoveryReauthOpen(false);
      setRecoveryPassword('');
      setRecoveryCode('');
      await mfaRes.reload();
      feedback.success('恢复码已重新生成');
    } catch (reason) {
      feedback.error(reason, '生成恢复码失败');
    } finally {
      setRecoveringCodes(false);
    }
  }

  const apiKeyColumns: TableColumnsType<ApiKeyRow> = [
    {
      title: '名称',
      key: 'name',
      render: (_value, row) => (
        <div className="entity-cell compact">
          <span className="entity-icon"><AppIcon name="key" size="sm" /></span>
          <div>
            <strong>{safeText(row.name || row.prefix || row.id)}</strong>
            <small>{row.prefix ? `前缀 ${row.prefix}` : '明文不会再次显示'}</small>
            {compact ? (
              <span className="account-row-meta">
                权限：{Array.isArray(row.scopes) ? row.scopes.join(', ') : safeText(row.permissions || row.scopes || '继承账号权限')}
                <br />最近使用：{row.last_used_at ? formatDate(row.last_used_at) : '尚未使用'}
                <br />过期时间：{row.expires_at ? formatDate(row.expires_at) : '不过期'}
              </span>
            ) : null}
          </div>
        </div>
      ),
    },
    {
      title: '权限',
      key: 'permissions',
      render: (_value, row) => (Array.isArray(row.scopes)
        ? row.scopes.join(', ')
        : safeText(row.permissions || row.scopes || '继承账号权限')),
    },
    {
      title: '最近使用',
      dataIndex: 'last_used_at',
      width: 170,
      render: (value?: string) => (value ? formatDate(value) : '尚未使用'),
    },
    {
      title: '过期时间',
      dataIndex: 'expires_at',
      width: 170,
      render: (value?: string | null) => (value ? formatDate(value) : '不过期'),
    },
    {
      title: '',
      key: 'actions',
      width: 76,
      align: 'right',
      render: (_value, row) => (
        <Tooltip title="撤销 API Key">
          <Button
            danger
            type="text"
            icon={<AppIcon name="trash" size="sm" />}
            aria-label="撤销 API Key"
            onClick={() => deleteApiKey(row)}
          />
        </Tooltip>
      ),
    },
  ];

  const sshColumns: TableColumnsType<SshKeyRow> = [
    {
      title: '名称',
      key: 'name',
      render: (_value, row) => (
        <div className="entity-cell compact">
          <span className="entity-icon"><AppIcon name="lock" size="sm" /></span>
          <div>
            <strong>{safeText(row.name || row.id)}</strong>
            <small className="mono">{row.fingerprint || '暂无指纹信息'}</small>
            {compact ? (
              <span className="account-row-meta">
                {row.public_key ? <><span className="mono">{`${row.public_key.slice(0, 32)}${row.public_key.length > 32 ? '…' : ''}`}</span><br /></> : null}
                最近使用：{row.last_used_at ? formatDate(row.last_used_at) : '尚未使用'}
                <br />添加时间：{formatDate(row.created_at)}
              </span>
            ) : null}
          </div>
        </div>
      ),
    },
    {
      title: '公钥摘要',
      dataIndex: 'public_key',
      ellipsis: true,
      render: (value?: string) => (value ? `${value.slice(0, 62)}${value.length > 62 ? '…' : ''}` : '—'),
    },
    {
      title: '最近使用',
      dataIndex: 'last_used_at',
      width: 170,
      render: (value?: string | null) => (value ? formatDate(value) : '尚未使用'),
    },
    {
      title: '添加时间',
      dataIndex: 'created_at',
      width: 170,
      render: (value?: string) => formatDate(value),
    },
    {
      title: '',
      key: 'actions',
      width: 76,
      align: 'right',
      render: (_value, row) => (
        <Tooltip title="删除 SSH 公钥">
          <Button
            danger
            type="text"
            icon={<AppIcon name="trash" size="sm" />}
            aria-label="删除 SSH 公钥"
            onClick={() => deleteSshKey(row)}
          />
        </Tooltip>
      ),
    },
  ];

  const userQuota = quotaRes.data?.user;
  const bytePercent = quotaPercent('bytes', userQuota);
  const filePercent = quotaPercent('files', userQuota);
  const groupQuotas = useMemo(() => quotaRes.data?.groups || [], [quotaRes.data?.groups]);
  const groupDisplayMap = useMemo(() => {
    const map = new Map<number, string>();
    for (const group of me?.groups || []) {
      const label = (group.display_name || '').trim() || (group.name || '').trim();
      if (group.group_id && label) {
        map.set(group.group_id, label);
      }
    }
    return map;
  }, [me?.groups]);

  return (
    <div className="page-body account-page fb-page-enter">
      <PageHeading
        title="账号与安全"
        actions={(
          <Button
            icon={<AppIcon name="refresh" size="sm" />}
            onClick={() => {
              void quotaRes.reload();
              void apiKeyRes.reload();
              void sshRes.reload();
              void mfaRes.reload();
            }}
          >
            刷新
          </Button>
        )}
      />

      <section className="content-card account-card">
        <Tabs
          activeKey={activeTab}
          onChange={setActiveTab}
          items={[
            {
              key: 'overview',
              label: '账号概览',
              children: (
                <div className="account-grid">
                  <Card className="identity-card" bordered={false}>
                    <div className="account-avatar">{(me?.user.display_name || me?.user.username || 'U').slice(0, 1)}</div>
                    <div>
                      <h2>{me?.user.display_name || me?.user.username}</h2>
                      <p>{me?.user.username} · {me?.user.role === 'admin' ? '系统管理员' : '平台用户'}</p>
                      <Space wrap size={[6, 6]}>
                        <Tag color={me?.user.status === 'active' ? 'green' : undefined}>
                          {me?.user.status === 'active' ? '正常' : me?.user.status === 'disabled' ? '已禁用' : me?.user.status || '状态未知'}
                        </Tag>
                        {me?.provider ? <Tag>{me.provider}</Tag> : null}
                        {me?.expires_at ? <Tag>会话至 {formatDate(me.expires_at)}</Tag> : null}
                      </Space>
                    </div>
                  </Card>
                  <Card className="quota-card" bordered={false} loading={quotaRes.loading}>
                    <div className="quota-heading">
                      <div>
                        <span>个人空间用量</span>
                        <strong>{quotaRes.error ? '暂时无法读取' : formatBytes(Number(userQuota?.bytes || 0))}</strong>
                      </div>
                      {userQuota?.stale ? <Tag color="warning">统计待刷新</Tag> : null}
                    </div>
                    {quotaRes.error ? (
                      <ErrorBlock compact title="配额信息不可用" error={quotaRes.error} onRetry={() => void quotaRes.reload()} />
                    ) : (
                      <>
                        <div className="quota-metric">
                          <span>存储</span>
                          <Progress
                            percent={bytePercent ?? 0}
                            showInfo={bytePercent !== null}
                            status={bytePercent !== null && bytePercent >= 90 ? 'exception' : 'normal'}
                          />
                          <small>
                            {formatBytes(Number(userQuota?.bytes || 0))}
                            {' / '}
                            {Number(userQuota?.quota_bytes || 0) > 0 ? formatBytes(Number(userQuota?.quota_bytes)) : '未设置上限'}
                          </small>
                        </div>
                        <div className="quota-metric">
                          <span>文件数</span>
                          <Progress
                            percent={filePercent ?? 0}
                            showInfo={filePercent !== null}
                            status={filePercent !== null && filePercent >= 90 ? 'exception' : 'normal'}
                          />
                          <small>
                            {Number(userQuota?.files || 0).toLocaleString('zh-CN')}
                            {' / '}
                            {Number(userQuota?.quota_files || 0) > 0 ? Number(userQuota?.quota_files).toLocaleString('zh-CN') : '未设置上限'}
                          </small>
                        </div>
                      </>
                    )}
                  </Card>
                  <Card className="security-summary" bordered={false}>
                    <Descriptions
                      column={1}
                      size="small"
                      items={[
                        { key: 'username', label: '账号', children: me?.user.username || '—' },
                        { key: 'email', label: '邮箱', children: me?.user.email || '未设置' },
                        { key: 'groups', label: '用户组', children: me?.groups?.map((group) => group.display_name || group.name).join('、') || '无' },
                        { key: 'permissions', label: '权限', children: me?.permissions?.join(', ') || '—' },
                      ]}
                    />
                  </Card>
                </div>
              ),
            },
            {
              key: 'mfa',
              label: '两步验证',
              children: (
                <div className="security-panel">
                  <div className="security-panel-head">
                    <div className="security-icon"><AppIcon name="account" size="lg" /></div>
                    <div>
                      <h2>基于时间的一次性密码</h2>
                      <p>使用认证器应用保护账号。</p>
                    </div>
                    <Tag color={mfaEnabled === true ? 'green' : mfaEnabled === false ? 'default' : 'blue'}>
                      {mfaEnabled === true ? '已启用' : mfaEnabled === false ? '未启用' : '状态待确认'}
                    </Tag>
                  </div>
                  {mfaRes.error ? (
                    <div className="section-alert">
                      <ErrorBlock compact title="两步验证状态不可用" error={mfaRes.error} onRetry={() => void mfaRes.reload()} />
                    </div>
                  ) : null}
                  <div className="mfa-status-strip">
                    <span>可用恢复码 <strong>{mfaRecoveryCount}</strong> 个</span>
                    {mfaLockedUntil ? <span className="danger-text">验证锁定至 {formatDate(mfaLockedUntil)}</span> : null}
                  </div>

                  {mfaSetup ? (
                    <Card bordered={false} className="mfa-setup-card">
                      <ol>
                        <li>在认证器中手动输入下方密钥，或打开返回的 otpauth 地址。</li>
                        <li>输入认证器生成的 6 位动态验证码完成启用。</li>
                      </ol>
                      <div className="secret-field">
                        <span>设置密钥</span>
                        <Input
                          value={String(mfaSetup.secret || '')}
                          readOnly
                          addonAfter={mfaSetup.secret ? (
                            <CopyButton type="text" size="small" text={String(mfaSetup.secret)} successMessage="密钥已复制" />
                          ) : null}
                        />
                      </div>
                      {mfaSetup.otpauth_url ? (
                        <div className="secret-field">
                          <span>认证器 URI</span>
                          <Input.TextArea value={String(mfaSetup.otpauth_url)} readOnly autoSize={{ minRows: 2, maxRows: 4 }} />
                        </div>
                      ) : null}
                      <div className="mfa-enable-row">
                        <Input.Password
                          value={mfaSetupPassword}
                          onChange={(event) => setMfaSetupPassword(event.target.value)}
                          autoComplete="current-password"
                          placeholder="当前登录密码"
                        />
                        <Input
                          value={mfaEnableCode}
                          onChange={(event) => setMfaEnableCode(event.target.value)}
                          autoComplete="one-time-code"
                          maxLength={64}
                          placeholder="6 位动态验证码"
                        />
                        <Button type="primary" loading={mfaEnabling} onClick={() => void enableMfa()}>
                          验证并启用
                        </Button>
                      </div>
                    </Card>
                  ) : (
                    <Space wrap>
                      <Button type="primary" loading={mfaSetupLoading} disabled={Boolean(mfaLockedUntil)} onClick={() => void beginMfaSetup()}>
                        {mfaEnabled ? '重新配置认证器' : '开始配置两步验证'}
                      </Button>
                      <Button disabled={!mfaEnabled} onClick={() => setMfaDisableOpen(true)}>停用两步验证</Button>
                      <Button disabled={!mfaEnabled} onClick={() => setRecoveryReauthOpen(true)}>
                        重新生成恢复码
                      </Button>
                    </Space>
                  )}

                  {recoveryCodes.length ? (
                    <>
                      <Divider />
                      <Alert
                        type="warning"
                        showIcon
                        message="恢复码只展示一次"
                        description="请离线保存到安全位置。恢复码可用于在无法使用认证器时登录。"
                      />
                      <div className="recovery-grid">
                        {recoveryCodes.map((code) => <code key={code}>{code}</code>)}
                      </div>
                      <CopyButton text={recoveryCodes.join('\n')} successMessage="恢复码已复制" label="复制全部恢复码" />
                    </>
                  ) : null}
                </div>
              ),
            },
            {
              key: 'password',
              label: '登录密码',
              children: (
                <div className="security-panel narrow">
                  <div className="security-panel-head">
                    <div className="security-icon"><AppIcon name="lock" size="lg" /></div>
                    <div>
                      <h2>修改登录密码</h2>
                      <p>修改成功后需要重新登录。</p>
                    </div>
                  </div>
                  <Form form={passwordForm} layout="vertical" requiredMark={false} onFinish={() => void changePassword()}>
                    <Form.Item label="当前密码" name="old_password" rules={[{ required: true, message: '请输入当前密码' }]}>
                      <Input.Password autoComplete="current-password" />
                    </Form.Item>
                    <Form.Item
                      label="新密码"
                      name="new_password"
                      rules={[
                        { required: true, message: '请输入新密码' },
                        {
                          min: Number(info?.auth?.password_min_length || 1),
                          message: `密码至少 ${Number(info?.auth?.password_min_length || 1)} 位`,
                        },
                      ]}
                    >
                      <Input.Password autoComplete="new-password" />
                    </Form.Item>
                    <Form.Item
                      label="确认新密码"
                      name="confirm"
                      dependencies={['new_password']}
                      rules={[
                        { required: true, message: '请再次输入新密码' },
                        ({ getFieldValue }) => ({
                          validator(_, value) {
                            return !value || getFieldValue('new_password') === value
                              ? Promise.resolve()
                              : Promise.reject(new Error('两次输入的密码不一致'));
                          },
                        }),
                      ]}
                    >
                      <Input.Password autoComplete="new-password" />
                    </Form.Item>
                    <Button type="primary" htmlType="submit" icon={<AppIcon name="save" size="sm" />} loading={passwordSaving}>
                      修改密码
                    </Button>
                  </Form>
                </div>
              ),
            },
            {
              key: 'apikeys',
              label: 'API Keys',
              children: (
                <>
                  {apiKeyRes.error ? (
                    <ErrorBlock compact title="暂时无法加载 API Key" error={apiKeyRes.error} onRetry={() => void apiKeyRes.reload()} />
                  ) : null}
                  <div className="table-toolbar">
                    <span className="table-toolbar-note">用于脚本和 CLI，明文只在创建时显示一次。</span>
                    <Button type="primary" icon={<AppIcon name="plus" size="sm" />} onClick={() => setApiKeyModal(true)}>创建 API Key</Button>
                  </div>
                  <Table<ApiKeyRow>
                    rowKey="id"
                    loading={apiKeyRes.loading}
                    columns={compact ? apiKeyColumns.filter((column) => column.key === 'name' || column.key === 'actions') : apiKeyColumns}
                    tableLayout={compact ? 'fixed' : undefined}
                    dataSource={apiKeyRes.data.items}
                    pagination={apiKeyRes.data.total > apiKeyRes.data.items.length ? { pageSize: 50, total: apiKeyRes.data.total } : false}
                    locale={{ emptyText: <EmptyBlock description={apiKeyRes.error ? '加载失败，请重试' : '尚未创建 API Key'} /> }}
                    scroll={compact ? undefined : { x: 760 }}
                  />
                </>
              ),
            },
            {
              key: 'ssh',
              label: 'SSH 公钥',
              children: (
                <>
                  {sshRes.error ? (
                    <ErrorBlock compact title="暂时无法加载 SSH 公钥" error={sshRes.error} onRetry={() => void sshRes.reload()} />
                  ) : null}
                  <div className="table-toolbar">
                    <span className="table-toolbar-note">仅接受 OpenSSH 格式公钥。私钥始终保存在你的本地设备。</span>
                    <Button type="primary" icon={<AppIcon name="plus" size="sm" />} onClick={() => setSshModal(true)}>添加公钥</Button>
                  </div>
                  <Table<SshKeyRow>
                    rowKey="id"
                    loading={sshRes.loading}
                    columns={compact ? sshColumns.filter((column) => column.key === 'name' || column.key === 'actions') : sshColumns}
                    tableLayout={compact ? 'fixed' : undefined}
                    dataSource={sshRes.data.items}
                    pagination={sshRes.data.total > sshRes.data.items.length ? { pageSize: 50, total: sshRes.data.total } : false}
                    locale={{ emptyText: <EmptyBlock description={sshRes.error ? '加载失败，请重试' : '尚未添加 SSH 公钥'} /> }}
                    scroll={compact ? undefined : { x: 760 }}
                  />
                </>
              ),
            },
            {
              key: 'groups',
              label: '用户组配额',
              children: quotaRes.loading && !groupQuotas.length ? (
                <LoadingBlock text="正在加载配额" />
              ) : quotaRes.error && !groupQuotas.length ? (
                <ErrorBlock compact title="用户组配额加载失败" error={quotaRes.error} onRetry={() => void quotaRes.reload()} />
              ) : groupQuotas.length ? (
                <div className="quota-group-grid">
                  {groupQuotas.map((entry) => {
                    const used = Number(entry.bytes || 0);
                    const limit = Number(entry.quota_bytes || 0);
                    const pct = limit > 0 ? Math.min(100, Math.round((used / limit) * 100)) : null;
                    const displayName = entry.display_name?.trim() || groupDisplayMap.get(Number(entry.subject_id || 0)) || entry.name?.trim() || `用户组 ${entry.subject_id}`;
                    return (
                      <Card key={entry.key || `${entry.subject_id}-${entry.name}`} bordered={false}>
                        <div className="quota-heading">
                          <div>
                            <span title={entry.name && displayName !== entry.name ? entry.name : undefined}>{displayName}</span>
                            <strong>{formatBytes(used)}</strong>
                          </div>
                          {entry.stale ? <Tag color="warning">待刷新</Tag> : <Tag color="green">已统计</Tag>}
                        </div>
                        <Statistic
                          title={limit > 0 ? `额度 ${formatBytes(limit)}` : '未设置存储额度'}
                          value={Number(entry.files || 0)}
                          suffix="个文件"
                        />
                        {pct !== null ? <Progress percent={pct} size="small" /> : null}
                      </Card>
                    );
                  })}
                </div>
              ) : <EmptyBlock description="当前账号没有可显示的用户组配额" />,
            },
            {
              key: 'preferences',
              label: '外观与交互',
              children: (
                <div className="security-panel narrow">
                  <div className="security-panel-head">
                    <div className="security-icon"><AppIcon name="sun" size="lg" /></div>
                    <div>
                      <h2>外观与无障碍偏好</h2>
                      <p>仅保存在当前浏览器。</p>
                    </div>
                  </div>
                  <Space direction="vertical" size={18} style={{ width: '100%' }}>
                    <div>
                      <div className="dialog-hint" style={{ marginBottom: 8 }}>主题模式</div>
                      <Segmented<ThemeMode>
                        block
                        value={themeMode}
                        onChange={setThemeMode}
                        options={[
                          { value: 'light', label: '浅色模式', icon: <AppIcon name="sun" size="xs" /> },
                          { value: 'dark', label: '深色模式', icon: <AppIcon name="moon" size="xs" /> },
                          { value: 'system', label: '跟随系统', icon: <AppIcon name="system" size="xs" /> },
                        ]}
                      />
                    </div>
                    <div className="mfa-status-strip">
                      <div>
                        <strong>减弱动态效果</strong>
                        <div className="muted small">关闭页面切换、卡片悬浮和弹层过渡动画</div>
                      </div>
                      <Switch aria-label="减弱动态效果" checked={reducedMotion} onChange={setReducedMotion} />
                    </div>
                    <div className="mfa-status-strip">
                      <div>
                        <strong>侧栏存储空间顺序</strong>
                        <div className="muted small">可通过侧栏拖拽或菜单调整空间显示顺序</div>
                      </div>
                      <Button
                        onClick={() => {
                          resetMountOrder();
                          feedback.success('已恢复默认空间排序');
                        }}
                      >
                        恢复默认顺序
                      </Button>
                    </div>
                  </Space>
                </div>
              ),
            },
          ]}
        />
      </section>

      <Modal
        open={apiKeyModal}
        title="创建 API Key"
        okText="创建"
        cancelText="取消"
        confirmLoading={apiKeySaving}
        onOk={() => void createApiKey()}
        onCancel={() => setApiKeyModal(false)}
      >
        <Form form={apiKeyForm} layout="vertical" requiredMark={false}>
          <Form.Item label="名称" name="name" rules={[{ required: true, message: '请输入便于识别的名称' }]}>
            <Input placeholder="例如：训练脚本 / 数据同步" maxLength={120} />
          </Form.Item>
          <div className="form-grid">
            <Form.Item label="有效天数" name="expires_in_days" extra="留空表示由服务端默认策略决定">
              <InputNumber min={1} max={3650} precision={0} style={{ width: '100%' }} />
            </Form.Item>
            <Form.Item label="访问范围" name="scope" initialValue="read" rules={[{ required: true }]}>
              <Select
                options={[
                  { value: 'read', label: '只读：GET/HEAD' },
                  { value: 'write', label: '读写：允许写方法，仍受账号权限限制' },
                ]}
              />
            </Form.Item>
          </div>
        </Form>
      </Modal>

      <Modal
        open={sshModal}
        title="添加 SSH 公钥"
        okText="添加"
        cancelText="取消"
        width={720}
        confirmLoading={sshSaving}
        onOk={() => void createSshKey()}
        onCancel={() => setSshModal(false)}
      >
        <Form form={sshForm} layout="vertical" requiredMark={false}>
          <Form.Item label="名称" name="name" rules={[{ required: true, message: '请输入公钥名称' }]}>
            <Input placeholder="例如：工作站" maxLength={120} />
          </Form.Item>
          <Form.Item
            label="OpenSSH 公钥"
            name="public_key"
            rules={[{ required: true, message: '请粘贴公钥' }]}
          >
            <Input.TextArea rows={6} className="mono" placeholder="ssh-ed25519 AAAA… user@host" />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        open={mfaReconfigureOpen}
        title="重新配置认证器"
        okText="继续"
        cancelText="取消"
        confirmLoading={mfaSetupLoading}
        onOk={() => void startMfaReconfigure()}
        onCancel={() => setMfaReconfigureOpen(false)}
      >
        <Alert
          type="info"
          showIcon
          message="先验证当前两步验证"
          description="请输入当前密码和认证器验证码或恢复码，验证通过后会生成新的认证器密钥。"
        />
        <div className="dialog-form mfa-disable-form">
          <Input.Password
            value={mfaCurrentPassword}
            onChange={(event) => setMfaCurrentPassword(event.target.value)}
            placeholder="当前登录密码"
            autoComplete="current-password"
          />
          <Input
            value={mfaCurrentCode}
            onChange={(event) => setMfaCurrentCode(event.target.value)}
            maxLength={64}
            placeholder="当前动态验证码或恢复码"
            autoComplete="one-time-code"
          />
        </div>
      </Modal>

      <Modal
        open={recoveryReauthOpen}
        title="重新生成恢复码"
        okText="生成新恢复码"
        cancelText="取消"
        confirmLoading={recoveringCodes}
        onOk={() => void regenerateRecoveryCodes()}
        onCancel={() => setRecoveryReauthOpen(false)}
      >
        <Alert
          type="warning"
          showIcon
          message="现有恢复码将全部失效"
          description="请输入当前密码和认证器验证码或一个当前可用的恢复码。"
        />
        <div className="dialog-form mfa-disable-form">
          <Input.Password
            value={recoveryPassword}
            onChange={(event) => setRecoveryPassword(event.target.value)}
            placeholder="当前登录密码"
            autoComplete="current-password"
          />
          <Input
            value={recoveryCode}
            onChange={(event) => setRecoveryCode(event.target.value)}
            maxLength={64}
            placeholder="动态验证码或当前恢复码"
            autoComplete="one-time-code"
          />
        </div>
      </Modal>

      <Modal
        open={mfaDisableOpen}
        title="停用两步验证"
        okText="确认停用"
        okButtonProps={{ danger: true }}
        cancelText="取消"
        confirmLoading={mfaDisabling}
        onOk={() => void disableMfa()}
        onCancel={() => setMfaDisableOpen(false)}
      >
        <Alert
          type="warning"
          showIcon
          message="停用后账号仅由密码保护"
          description="请填写当前密码，或提供认证器验证码 / 恢复码；具体校验要求以当前安全策略为准。"
        />
        <div className="dialog-form mfa-disable-form">
          <Input.Password
            value={mfaDisablePassword}
            onChange={(event) => setMfaDisablePassword(event.target.value)}
            placeholder="当前密码（按服务端要求）"
            autoComplete="current-password"
          />
          <Input
            value={mfaDisableCode}
            onChange={(event) => setMfaDisableCode(event.target.value)}
            maxLength={64}
            placeholder="动态验证码或恢复码（按服务端要求）"
            autoComplete="one-time-code"
          />
        </div>
      </Modal>
    </div>
  );
}
