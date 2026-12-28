import { useEffect, useState } from 'react';
import {
  App as AntApp,
  Alert,
  Button,
  Card,
  Col,
  Descriptions,
  Form,
  Input,
  InputNumber,
  Modal,
  Row,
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
import { api, expectList } from '../../api/client';
import { EmptyBlock } from '../../components/Common';
import { AppIcon } from '../../components/ui/AppIcon';
import { formatError, useFeedback } from '../../hooks/useFeedback';
import type { JsonRecord, SettingEntry } from '../../types';
import { formatBytes, formatDate, jsonText, safeText } from '../../utils';
import {
  AdminResourcePanel,
  AdminSectionIntro,
  JsonResourcePanel,
  SingletonJsonPanel,
  stackColumns,
  useCompact,
} from './common';
import '../../styles/pages-admin.css';

function asRecord(value: unknown): JsonRecord {
  return value && typeof value === 'object' && !Array.isArray(value) ? value as JsonRecord : {};
}

function rowKey(row: JsonRecord, preferred = 'id'): string {
  return String(row[preferred] ?? row.id ?? row.key ?? row.name ?? JSON.stringify(row).slice(0, 32));
}

function stringList(value: unknown): string[] {
  if (Array.isArray(value)) return value.map(String);
  if (typeof value === 'string') {
    return value.split(/[,，;\n]+/).map((item) => item.trim()).filter(Boolean);
  }
  return [];
}

export function SettingsPanel() {
  const compact = useCompact();
  const feedback = useFeedback();
  const { modal } = AntApp.useApp();
  const [rows, setRows] = useState<SettingEntry[]>([]);
  const [total, setTotal] = useState(0);
  const [prefix, setPrefix] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);
  const [editorOpen, setEditorOpen] = useState(false);
  const [editingKey, setEditingKey] = useState<string | null>(null);
  const [keyName, setKeyName] = useState('');
  const [valueDraft, setValueDraft] = useState('{}');
  const [secret, setSecret] = useState(false);
  const [saving, setSaving] = useState(false);
  const [draftError, setDraftError] = useState<string | null>(null);

  useEffect(() => {
    let active = true;
    setLoading(true);
    api.raw<unknown>('/admin/settings', { query: { prefix: prefix.trim() || undefined } })
      .then((response) => {
        const list = expectList<SettingEntry>(response, '/admin/settings');
        if (!active) return;
        setRows(list.items);
        setTotal(list.total);
        setError(null);
      })
      .catch((reason) => {
        if (active) setError(formatError(reason));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [prefix, refreshTick]);

  function openCreate() {
    setEditingKey(null);
    setKeyName('');
    setValueDraft('""');
    setSecret(false);
    setDraftError(null);
    setEditorOpen(true);
  }

  function openEdit(row: SettingEntry) {
    setEditingKey(row.key);
    setKeyName(row.key);
    setValueDraft(jsonText(row.value));
    setSecret(Boolean(row.secret));
    setDraftError(null);
    setEditorOpen(true);
  }

  async function save() {
    let value: unknown;
    try {
      value = JSON.parse(valueDraft);
    } catch (reason) {
      setDraftError(`配置值必须是合法 JSON：${formatError(reason)}`);
      return;
    }
    if (!keyName.trim()) {
      setDraftError('设置键不能为空');
      return;
    }
    if (secret && typeof value !== 'string') {
      setDraftError('敏感设置的 value 必须是 JSON 字符串');
      return;
    }
    setSaving(true);
    try {
      await api.raw('/admin/settings', {
        method: editingKey ? 'PUT' : 'POST',
        body: { key: keyName.trim(), value, secret },
      });
      feedback.success(editingKey ? '设置已更新' : '设置已创建');
      setEditorOpen(false);
      setRefreshTick((current) => current + 1);
    } catch (reason) {
      setDraftError(formatError(reason));
    } finally {
      setSaving(false);
    }
  }

  function remove(row: SettingEntry) {
    modal.confirm({
      title: `删除设置“${row.key}”？`,
      content: '删除后依赖该设置的功能会回到代码默认值或显示配置缺失。',
      okText: '删除',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.raw(`/admin/settings/${encodeURIComponent(row.key)}`, {
            method: 'DELETE',
            query: { key: row.key },
          });
          feedback.success('设置已删除');
          setRefreshTick((current) => current + 1);
        } catch (reason) {
          feedback.error(reason, '删除设置失败');
          throw reason;
        }
      },
    });
  }

  const columns: TableColumnsType<SettingEntry> = [
    {
      title: '设置键',
      dataIndex: 'key',
      width: 280,
      render: (value: string) => <code>{value}</code>,
    },
    {
      title: '值',
      dataIndex: 'value',
      ellipsis: true,
      render: (value: unknown, row) => row.secret
        ? <Tag color="purple">敏感值已脱敏</Tag>
        : <code className="inline-json">{safeText(value)}</code>,
    },
    {
      title: '类型',
      dataIndex: 'secret',
      width: 100,
      render: (value?: boolean) => value ? <Tag color="purple">密文</Tag> : <Tag>普通</Tag>,
    },
    {
      title: '更新时间',
      dataIndex: 'updated_at',
      width: 180,
      render: (value?: string) => formatDate(value),
    },
    {
      title: '',
      width: 100,
      align: 'right',
      render: (_value, row) => (
        <Space size={0}>
          <Tooltip title="编辑"><Button type="text" icon={<AppIcon name="edit" size="sm" />} aria-label="编辑设置" onClick={() => openEdit(row)} /></Tooltip>
          <Tooltip title="删除"><Button type="text" danger icon={<AppIcon name="trash" size="sm" />} aria-label="删除设置" onClick={() => remove(row)} /></Tooltip>
        </Space>
      ),
    },
  ];

  return (
    <div>
      <AdminSectionIntro
        title="平台设置"
        description="按模块键值存储，敏感值加密保存，列表中脱敏显示。"
        actions={(
          <Space>
            <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => setRefreshTick((current) => current + 1)}>刷新</Button>
            <Button type="primary" icon={<AppIcon name="plus" size="sm" />} onClick={openCreate}>新建设置</Button>
          </Space>
        )}
      />
      {error ? (
        <Alert
          className="section-alert"
          type="error"
          showIcon
          message="设置接口不可用"
          description={error}
          action={<Button size="small" onClick={() => setRefreshTick((current) => current + 1)}>重试</Button>}
        />
      ) : null}
      <div className="table-toolbar">
        <Input.Search
          allowClear
          prefix={<AppIcon name="search" size="sm" />}
          placeholder="按设置键前缀筛选"
          onSearch={(value) => setPrefix(value.trim())}
        />
        <span className="table-toolbar-note">共 {total} 项</span>
      </div>
      <Table<SettingEntry>
        rowKey="key"
        loading={loading}
        columns={stackColumns(columns, compact, 0)}
        dataSource={rows}
        pagination={false}
        locale={{ emptyText: <EmptyBlock description={error ? '加载失败，请重试' : '没有匹配的平台设置'} /> }}
        scroll={compact ? undefined : { x: 900 }}
      />

      <Modal
        rootClassName="admin-modal"
        open={editorOpen}
        title={editingKey ? '编辑平台设置' : '新建平台设置'}
        okText={editingKey ? '保存' : '创建'}
        cancelText="取消"
        width={720}
        confirmLoading={saving}
        onOk={() => void save()}
        onCancel={() => setEditorOpen(false)}
      >
        <Form layout="vertical" requiredMark={false}>
          <Form.Item label="设置键" required>
            <Input
              value={keyName}
              disabled={Boolean(editingKey)}
              onChange={(event) => setKeyName(event.target.value)}
              placeholder="module.config_key"
            />
          </Form.Item>
          <Form.Item label="配置值（JSON）" required extra={secret ? '敏感模式要求 JSON 字符串，例如 "s3cr3t"' : '支持对象、数组、字符串、数字和布尔值'}>
            <Input.TextArea
              className="mono"
              rows={10}
              value={valueDraft}
              onChange={(event) => {
                setValueDraft(event.target.value);
                setDraftError(null);
              }}
              status={draftError ? 'error' : undefined}
            />
          </Form.Item>
          <Form.Item label="作为敏感值加密保存">
            <Switch checked={secret} onChange={setSecret} />
          </Form.Item>
        </Form>
        {draftError ? <Alert type="error" showIcon message={draftError} /> : null}
      </Modal>
    </div>
  );
}

interface AuditRow extends JsonRecord {
  id?: string | number;
  created_at?: string;
  time?: string;
  user?: string;
  username?: string;
  type?: string;
  protocol?: string;
  path?: string;
  ip?: string;
  status?: string;
}

export function AuditPanel() {
  const compact = useCompact();
  const feedback = useFeedback();
  const [rows, setRows] = useState<AuditRow[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(100);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [exporting, setExporting] = useState(false);
  const [refreshTick, setRefreshTick] = useState(0);
  const [filterForm] = Form.useForm<{
    user?: string;
    type?: string;
    protocol?: string;
    from?: string;
    to?: string;
    path?: string;
  }>();
  const [filters, setFilters] = useState<JsonRecord>({});

  useEffect(() => {
    let active = true;
    setLoading(true);
    api.raw<unknown>('/admin/audit', {
      query: { ...filters, page, page_size: pageSize },
    })
      .then((response) => {
        const list = expectList<AuditRow>(response, '/admin/audit');
        if (!active) return;
        setRows(list.items);
        setTotal(list.total);
        setError(null);
      })
      .catch((reason) => {
        if (active) setError(formatError(reason));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [filters, page, pageSize, refreshTick]);

  function applyFilters(values: Record<string, string | undefined>) {
    setFilters(Object.fromEntries(Object.entries(values).filter(([, value]) => Boolean(value?.trim()))));
    setPage(1);
  }

  async function exportAudit() {
    setExporting(true);
    try {
      const csv = await api.raw<string>('/admin/audit/export', { query: filters });
      if (!csv || typeof csv !== 'string') throw new Error('导出接口未返回 CSV 文本');
      const blob = new Blob([csv], { type: 'text/csv;charset=utf-8' });
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      link.href = url;
      link.download = `audit-${new Date().toISOString().slice(0, 10)}.csv`;
      document.body.appendChild(link);
      link.click();
      link.remove();
      URL.revokeObjectURL(url);
      feedback.success('审计日志已导出');
    } catch (reason) {
      feedback.error(reason, '导出审计日志失败');
    } finally {
      setExporting(false);
    }
  }

  const columns: TableColumnsType<AuditRow> = [
    { title: '时间', key: 'time', width: 180, render: (_value, row) => formatDate(String(row.time || row.created_at || '')) },
    { title: '用户', key: 'user', width: 130, render: (_value, row) => safeText(row.username || row.user || '—') },
    { title: '类型', key: 'type', width: 130, render: (_value, row) => row.type ? <Tag>{safeText(row.type)}</Tag> : '—' },
    { title: '协议', key: 'protocol', width: 100, render: (_value, row) => safeText(row.protocol || '—') },
    { title: '路径', key: 'path', ellipsis: true, render: (_value, row) => safeText(row.virtual_path || row.target_path || row.request_path || '—') },
    { title: 'IP', dataIndex: 'ip', width: 140, ellipsis: true },
    {
      title: '结果',
      dataIndex: 'status',
      width: 110,
      render: (value?: string) => value
        ? <Tag color={['ok', 'success', 'allowed'].includes(value) ? 'green' : ['error', 'failed', 'denied'].includes(value) ? 'red' : undefined}>{value}</Tag>
        : '—',
    },
  ];

  return (
    <div>
      <AdminSectionIntro
        title="审计日志"
        description="查询各访问协议的安全事件，导出沿用当前筛选条件。"
        actions={(
          <Space>
            <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => setRefreshTick((current) => current + 1)}>刷新</Button>
            <Button icon={<AppIcon name="download" size="sm" />} loading={exporting} onClick={() => void exportAudit()}>导出 CSV</Button>
          </Space>
        )}
      />
      <Form form={filterForm} layout="inline" className="audit-filter" onFinish={applyFilters}>
        <Form.Item name="user"><Input placeholder="用户" allowClear /></Form.Item>
        <Form.Item name="type"><Input placeholder="事件类型" allowClear /></Form.Item>
        <Form.Item name="protocol">
          <Select
            allowClear
            placeholder="协议"
            options={['http', 'tus', 'sftp', 'webdav', 'wopi', 'task', 'share', 'system'].map((value) => ({ value, label: value }))}
          />
        </Form.Item>
        <Form.Item name="path"><Input placeholder="路径包含" allowClear /></Form.Item>
        <Form.Item name="from"><Input placeholder="起始 RFC3339" allowClear /></Form.Item>
        <Form.Item name="to"><Input placeholder="结束 RFC3339" allowClear /></Form.Item>
        <Form.Item>
          <Space>
            <Button type="primary" htmlType="submit">应用筛选</Button>
            <Button onClick={() => {
              filterForm.resetFields();
              setFilters({});
              setPage(1);
            }}>清除</Button>
          </Space>
        </Form.Item>
      </Form>
      {error ? (
        <Alert
          className="section-alert"
          type="error"
          showIcon
          message="审计接口不可用"
          description={error}
          action={<Button size="small" onClick={() => setRefreshTick((current) => current + 1)}>重试</Button>}
        />
      ) : null}
      <Table<AuditRow>
        rowKey={(row) => rowKey(row)}
        loading={loading}
        columns={stackColumns(columns, compact, 0)}
        dataSource={rows}
        locale={{ emptyText: <EmptyBlock description={error ? '加载失败，请重试' : '没有匹配的审计记录'} /> }}
        pagination={{
          current: page,
          pageSize,
          total,
          showSizeChanger: true,
          pageSizeOptions: [50, 100, 200, 500],
          showTotal: (count) => `共 ${count} 条`,
          onChange: (nextPage, nextSize) => {
            setPage(nextSize !== pageSize ? 1 : nextPage);
            setPageSize(nextSize);
          },
        }}
        scroll={compact ? undefined : { x: 1000 }}
      />
    </div>
  );
}

export function SecurityPanel() {
  return (
    <Tabs
      items={[
        {
          key: 'ip-lists',
          label: 'IP 规则',
          children: (
            <AdminResourcePanel
              resource="security/ip-lists"
              title="IP 白名单与黑名单"
              description="管理来源地址规则。allow 优先放行，deny 拒绝；CIDR 由后端规范化并校验。"
              help="IP 规则会影响登录、文件访问或分享访问；上线前请确认不会锁死当前管理员来源。"
              fields={[
                {
                  key: 'type',
                  label: '规则类型',
                  kind: 'select',
                  required: true,
                  initial: 'allow',
                  options: [{ value: 'allow', label: '允许' }, { value: 'deny', label: '拒绝' }],
                },
                { key: 'cidr', label: 'IP / CIDR', required: true, placeholder: '10.0.0.0/8' },
                { key: 'enabled', label: '启用', kind: 'switch', initial: true },
                { key: 'note', label: '说明', kind: 'textarea', wide: true },
              ]}
              columns={[
                { key: 'type', label: '类型' },
                { key: 'cidr', label: 'IP / CIDR', width: 220 },
                { key: 'enabled', label: '启用' },
                { key: 'note', label: '说明', width: 300 },
                { key: 'updated_at', label: '更新时间', width: 170 },
              ]}
            />
          ),
        },
        {
          key: 'bans',
          label: '封禁记录',
          children: (
            <AdminResourcePanel
              resource="security/bans"
              title="安全封禁"
              description="查看防爆破等策略产生的封禁记录，并在后端允许时解除。"
              fields={[
                { key: 'kind', label: '类型' },
                { key: 'subject', label: '封禁对象', wide: true },
                { key: 'cidr', label: '网络范围' },
                { key: 'active', label: '当前生效' },
                { key: 'permanent', label: '永久' },
                { key: 'failures', label: '失败次数' },
                { key: 'reason', label: '原因', wide: true },
                { key: 'banned_until', label: '到期时间' },
                { key: 'created_at', label: '创建时间' },
              ]}
              canCreate={false}
              canEdit={false}
              canDelete
            />
          ),
        },
        {
          key: 'settings',
          label: '安全策略',
          children: (
            <SingletonJsonPanel
              endpoint="/admin/security/settings"
              title="安全策略参数"
              description="读取并更新限流、封禁、密码和 IP 策略。保存前请核对外层模块契约。"
            />
          ),
        },
      ]}
    />
  );
}

interface EventCondition extends JsonRecord {
  type?: string;
  value?: string;
  values?: string[];
  min_bytes?: number;
  max_bytes?: number;
  negate?: boolean;
}

interface EventRule extends JsonRecord {
  id: string | number;
  name?: string;
  enabled?: boolean;
  trigger_list?: string[];
  cron?: string;
  condition_set?: EventCondition[];
  actions?: number[];
  max_retries?: number;
  description?: string;
  updated_at?: string;
}

interface EventRun extends JsonRecord {
  id: string | number;
  rule_id?: number;
  trigger?: string;
  status?: string;
  attempts?: number;
  error?: string;
  started_at?: string;
  finished_at?: string;
}

interface EventRuleForm {
  name: string;
  enabled: boolean;
  triggers: string;
  cron?: string;
  conditions: string;
  actions: string;
  max_retries: number;
  description?: string;
}

export function EventsPanel() {
  const compact = useCompact();
  const feedback = useFeedback();
  const { modal } = AntApp.useApp();
  const [activeTab, setActiveTab] = useState('rules');
  const [rules, setRules] = useState<EventRule[]>([]);
  const [ruleTotal, setRuleTotal] = useState(0);
  const [ruleLoading, setRuleLoading] = useState(false);
  const [ruleError, setRuleError] = useState<string | null>(null);
  const [ruleRefresh, setRuleRefresh] = useState(0);
  const [ruleModal, setRuleModal] = useState(false);
  const [editingRule, setEditingRule] = useState<EventRule | null>(null);
  const [savingRule, setSavingRule] = useState(false);
  const [ruleForm] = Form.useForm<EventRuleForm>();
  const [runs, setRuns] = useState<EventRun[]>([]);
  const [runTotal, setRunTotal] = useState(0);
  const [runPage, setRunPage] = useState(1);
  const [runLoading, setRunLoading] = useState(false);
  const [runError, setRunError] = useState<string | null>(null);
  const [runRefresh, setRunRefresh] = useState(0);
  const [runningId, setRunningId] = useState<string | null>(null);

  useEffect(() => {
    let active = true;
    setRuleLoading(true);
    api.adminList<EventRule>('event-rules', { page: 1, page_size: 100 })
      .then((response) => {
        const list = expectList<EventRule>(response, '/admin/event-rules');
        if (!active) return;
        setRules(list.items);
        setRuleTotal(list.total);
        setRuleError(null);
      })
      .catch((reason) => {
        if (active) setRuleError(formatError(reason));
      })
      .finally(() => {
        if (active) setRuleLoading(false);
      });
    return () => {
      active = false;
    };
  }, [ruleRefresh]);

  useEffect(() => {
    if (activeTab !== 'runs') return;
    let active = true;
    setRunLoading(true);
    api.adminList<EventRun>('event-runs', { page: runPage, page_size: 50 })
      .then((response) => {
        const list = expectList<EventRun>(response, '/admin/event-runs');
        if (!active) return;
        setRuns(list.items);
        setRunTotal(list.total);
        setRunError(null);
      })
      .catch((reason) => {
        if (active) setRunError(formatError(reason));
      })
      .finally(() => {
        if (active) setRunLoading(false);
      });
    return () => {
      active = false;
    };
  }, [activeTab, runPage, runRefresh]);

  function openCreateRule() {
    setEditingRule(null);
    ruleForm.resetFields();
    ruleForm.setFieldsValue({
      enabled: true,
      triggers: 'manual',
      conditions: '[]',
      actions: '',
      max_retries: 0,
    });
    setRuleModal(true);
  }

  function openEditRule(rule: EventRule) {
    setEditingRule(rule);
    ruleForm.setFieldsValue({
      name: String(rule.name || ''),
      enabled: Boolean(rule.enabled),
      triggers: stringList(rule.trigger_list).join(', '),
      cron: rule.cron || '',
      conditions: JSON.stringify(Array.isArray(rule.condition_set) ? rule.condition_set : [], null, 2),
      actions: Array.isArray(rule.actions) ? rule.actions.join(', ') : '',
      max_retries: Number(rule.max_retries || 0),
      description: String(rule.description || ''),
    });
    setRuleModal(true);
  }

  async function saveRule() {
    let values: EventRuleForm;
    try {
      values = await ruleForm.validateFields();
    } catch {
      return;
    }
    let conditions: unknown;
    try {
      conditions = JSON.parse(values.conditions || '[]');
      if (!Array.isArray(conditions)) throw new Error('条件必须是 JSON 数组');
    } catch (reason) {
      feedback.error(reason, '条件 JSON 格式错误');
      return;
    }
    const payload: JsonRecord = {
      name: values.name.trim(),
      enabled: Boolean(values.enabled),
      trigger_list: stringList(values.triggers),
      cron: values.cron?.trim() || '',
      condition_set: conditions,
      actions: stringList(values.actions).map(Number).filter((id) => Number.isFinite(id) && id > 0),
      max_retries: Number(values.max_retries || 0),
      description: values.description?.trim() || '',
    };
    setSavingRule(true);
    try {
      if (editingRule) {
        await api.adminUpdate('event-rules', editingRule.id, payload);
        feedback.success('事件规则已更新');
      } else {
        await api.adminCreate('event-rules', payload);
        feedback.success('事件规则已创建');
      }
      setRuleModal(false);
      setRuleRefresh((current) => current + 1);
    } catch (reason) {
      feedback.error(reason, editingRule ? '更新事件规则失败' : '创建事件规则失败');
    } finally {
      setSavingRule(false);
    }
  }

  function deleteRule(rule: EventRule) {
    modal.confirm({
      title: `删除事件规则“${rule.name || rule.id}”？`,
      content: '删除规则不会自动删除动作定义，但会停止后续触发。',
      okText: '删除',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.adminDelete('event-rules', rule.id);
          feedback.success('事件规则已删除');
          setRuleRefresh((current) => current + 1);
        } catch (reason) {
          feedback.error(reason, '删除事件规则失败');
          throw reason;
        }
      },
    });
  }

  async function runRule(rule: EventRule) {
    const triggers = stringList(rule.trigger_list);
    const trigger = triggers.includes('manual') ? 'manual' : triggers[0] || 'manual';
    setRunningId(String(rule.id));
    try {
      await api.adminAction('event-rules', rule.id, 'run', {
        trigger,
        protocol: 'http',
      });
      feedback.success(`已请求以 ${trigger} 触发规则，执行结果请查看运行记录`);
      setRunRefresh((current) => current + 1);
      setActiveTab('runs');
    } catch (reason) {
      feedback.error(reason, '触发事件规则失败');
    } finally {
      setRunningId(null);
    }
  }

  async function retryRun(run: EventRun) {
    try {
      await api.adminAction('event-runs', run.id, 'retry');
      feedback.success('重试请求已提交');
      setRunRefresh((current) => current + 1);
    } catch (reason) {
      feedback.error(reason, '重试事件运行失败');
    }
  }

  const ruleColumns: TableColumnsType<EventRule> = [
    {
      title: '规则',
      key: 'name',
      render: (_value, rule) => (
        <div>
          <strong>{rule.name || `规则 ${rule.id}`}</strong>
          <div className="muted small">{rule.description || '未填写说明'}</div>
        </div>
      ),
    },
    {
      title: '状态',
      dataIndex: 'enabled',
      width: 90,
      render: (value: boolean) => value ? <Tag color="green">启用</Tag> : <Tag>停用</Tag>,
    },
    {
      title: '触发器',
      dataIndex: 'trigger_list',
      width: 220,
      render: (value: unknown) => <Space size={[4, 4]} wrap>{stringList(value).map((item) => <Tag key={item}>{item}</Tag>)}</Space>,
    },
    {
      title: '条件 / 动作',
      key: 'counts',
      width: 150,
      render: (_value, rule) => `${Array.isArray(rule.condition_set) ? rule.condition_set.length : 0} 条件 · ${Array.isArray(rule.actions) ? rule.actions.length : 0} 动作`,
    },
    {
      title: '更新时间',
      dataIndex: 'updated_at',
      width: 170,
      render: (value?: string) => formatDate(value),
    },
    {
      title: '',
      width: 140,
      fixed: 'right',
      align: 'right',
      render: (_value, rule) => (
        <Space size={0}>
          <Tooltip title="手动触发">
            <Button
              type="text"
              icon={<AppIcon name="play" size="sm" />}
              loading={runningId === String(rule.id)}
              disabled={!rule.enabled}
              aria-label="手动触发规则"
              onClick={() => void runRule(rule)}
            />
          </Tooltip>
          <Tooltip title="编辑"><Button type="text" icon={<AppIcon name="edit" size="sm" />} aria-label="编辑规则" onClick={() => openEditRule(rule)} /></Tooltip>
          <Tooltip title="删除"><Button type="text" danger icon={<AppIcon name="trash" size="sm" />} aria-label="删除规则" onClick={() => deleteRule(rule)} /></Tooltip>
        </Space>
      ),
    },
  ];

  const runColumns: TableColumnsType<EventRun> = [
    { title: 'ID', dataIndex: 'id', width: 90 },
    { title: '规则', dataIndex: 'rule_id', width: 100 },
    { title: '触发器', dataIndex: 'trigger', width: 130, render: (value?: string) => value ? <Tag>{value}</Tag> : '—' },
    {
      title: '状态',
      dataIndex: 'status',
      width: 110,
      render: (value?: string) => <Tag color={value === 'success' ? 'green' : value === 'failed' ? 'red' : value === 'running' ? 'blue' : 'gold'}>{value || '未知'}</Tag>,
    },
    { title: '尝试', dataIndex: 'attempts', width: 80 },
    { title: '开始时间', dataIndex: 'started_at', width: 170, render: (value?: string) => formatDate(value) },
    { title: '结束时间', dataIndex: 'finished_at', width: 170, render: (value?: string) => formatDate(value) },
    { title: '错误', dataIndex: 'error', ellipsis: true, render: (value?: string) => value || '—' },
    {
      title: '',
      width: 80,
      render: (_value, run) => (
        <Tooltip title="重试失败运行">
          <Button
            type="text"
            icon={<AppIcon name="retry" size="sm" />}
            aria-label="重试失败运行"
            disabled={!['failed', 'error'].includes(String(run.status))}
            onClick={() => void retryRun(run)}
          />
        </Tooltip>
      ),
    },
  ];

  return (
    <div>
      <AdminSectionIntro
        title="事件规则"
        description="配置触发器、条件与动作；执行结果以运行记录为准。"
      />
      <Tabs
        activeKey={activeTab}
        onChange={setActiveTab}
        items={[
          {
            key: 'rules',
            label: '规则',
            children: (
              <>
                <div className="table-toolbar">
                  <span className="table-toolbar-note">共 {ruleTotal} 条规则</span>
                  <Space>
                    <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => setRuleRefresh((current) => current + 1)}>刷新</Button>
                    <Button type="primary" icon={<AppIcon name="plus" size="sm" />} onClick={openCreateRule}>新建规则</Button>
                  </Space>
                </div>
                {ruleError ? <Alert className="section-alert" type="error" showIcon message="事件规则接口不可用" description={ruleError} action={<Button size="small" onClick={() => setRuleRefresh((current) => current + 1)}>重试</Button>} /> : null}
                <Table<EventRule>
                  rowKey={(rule) => String(rule.id)}
                  loading={ruleLoading}
                  columns={stackColumns(ruleColumns, compact, 0)}
                  dataSource={rules}
                  pagination={false}
                  locale={{ emptyText: <EmptyBlock description={ruleError ? '加载失败，请重试' : '尚未配置事件规则'} /> }}
                  scroll={compact ? undefined : { x: 980 }}
                />
              </>
            ),
          },
          {
            key: 'actions',
            label: '动作',
            children: (
              <JsonResourcePanel
                resource="event-actions"
                title="事件动作"
                description="动作包含 webhook、邮件、文件操作、保留、配额、ICAP、PGP 等类型；以模块原始 JSON 字段提交。"
                help="删除仍被规则引用的动作会由后端返回冲突错误。"
              />
            ),
          },
          {
            key: 'runs',
            label: '运行记录',
            children: (
              <>
                <div className="table-toolbar admin-toolbar-end">
                  <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => setRunRefresh((current) => current + 1)}>刷新</Button>
                </div>
                {runError ? <Alert className="section-alert" type="error" showIcon message="运行记录接口不可用" description={runError} action={<Button size="small" onClick={() => setRunRefresh((current) => current + 1)}>重试</Button>} /> : null}
                <Table<EventRun>
                  rowKey={(run) => String(run.id)}
                  loading={runLoading}
                  columns={stackColumns(runColumns, compact, 3)}
                  dataSource={runs}
                  locale={{ emptyText: <EmptyBlock description={runError ? '加载失败，请重试' : '暂无事件运行记录'} /> }}
                  pagination={{
                    current: runPage,
                    pageSize: 50,
                    total: runTotal,
                    showSizeChanger: false,
                    onChange: setRunPage,
                  }}
                  scroll={compact ? undefined : { x: 1040 }}
                />
              </>
            ),
          },
          {
            key: 'webhook',
            label: 'Webhook 策略',
            children: (
              <SingletonJsonPanel
                endpoint="/admin/event-settings/webhook"
                title="Webhook 出站策略"
                description="更新超时、响应体上限、允许的 CIDR 和私网访问策略。"
              />
            ),
          },
          {
            key: 'smtp',
            label: '邮件动作',
            children: (
              <SingletonJsonPanel
                endpoint="/admin/event-settings/smtp"
                title="事件邮件 SMTP"
                description="该配置只用于事件邮件动作；分享验证码 SMTP 仍由分享模块设置管理。密码字段不会回显。"
              />
            ),
          },
        ]}
      />

      <Modal
        rootClassName="admin-modal"
        open={ruleModal}
        title={editingRule ? '编辑事件规则' : '新建事件规则'}
        okText={editingRule ? '保存' : '创建'}
        cancelText="取消"
        width={820}
        confirmLoading={savingRule}
        onOk={() => void saveRule()}
        onCancel={() => setRuleModal(false)}
      >
        <Form<EventRuleForm> form={ruleForm} layout="vertical" requiredMark={false}>
          <Row gutter={16}>
            <Col xs={24} md={16}>
              <Form.Item label="规则名称" name="name" rules={[{ required: true, message: '请输入规则名称' }]}>
                <Input maxLength={255} />
              </Form.Item>
            </Col>
            <Col xs={24} md={8}>
              <Form.Item label="启用" name="enabled" valuePropName="checked">
                <Switch />
              </Form.Item>
            </Col>
          </Row>
          <Row gutter={16}>
            <Col xs={24} md={14}>
              <Form.Item label="触发器" name="triggers" rules={[{ required: true, message: '至少配置一个触发器' }]} extra="用逗号分隔，例如 upload, delete, manual, cron">
                <Input />
              </Form.Item>
            </Col>
            <Col xs={24} md={10}>
              <Form.Item label="Cron" name="cron" extra="包含 cron 触发器时填写">
                <Input placeholder="0 */1 * * *" />
              </Form.Item>
            </Col>
          </Row>
          <Form.Item label="匹配条件（JSON 数组）" name="conditions" rules={[{ required: true }]}>
            <Input.TextArea
              className="mono"
              rows={8}
              placeholder={'[\n  {"type": "extension", "values": ["csv"]}\n]'}
            />
          </Form.Item>
          <Row gutter={16}>
            <Col xs={24} md={14}>
              <Form.Item label="动作 ID" name="actions" extra="用逗号分隔；可先在“动作”页签创建动作">
                <Input placeholder="1, 2, 3" />
              </Form.Item>
            </Col>
            <Col xs={24} md={10}>
              <Form.Item label="最大重试次数" name="max_retries">
                <InputNumber min={0} max={20} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
          </Row>
          <Form.Item label="说明" name="description">
            <Input.TextArea rows={2} maxLength={1024} />
          </Form.Item>
        </Form>
      </Modal>
    </div>
  );
}

interface ClusterNode extends JsonRecord {
  id: string;
  version?: string;
  status?: string;
  last_seen_at?: string;
  started_at?: string;
}

interface ClusterLimits extends JsonRecord {
  shared_database?: boolean;
  database_locks?: boolean;
  settings_polling?: boolean;
  all_protocols_upload_prescan?: boolean;
  wopi_state_shared?: boolean;
  note?: string;
}

interface ClusterSettings {
  heartbeat_seconds?: number;
  offline_seconds?: number;
  poll_seconds?: number;
  retention_hours?: number;
}

export function ClusterPanel() {
  const compact = useCompact();
  const feedback = useFeedback();
  const [nodes, setNodes] = useState<ClusterNode[]>([]);
  const [nodeTotal, setNodeTotal] = useState(0);
  const [limits, setLimits] = useState<ClusterLimits | null>(null);
  const [settings, setSettings] = useState<ClusterSettings | null>(null);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);
  const [form] = Form.useForm<ClusterSettings>();

  useEffect(() => {
    let active = true;
    setLoading(true);
    Promise.allSettled([
      api.adminList<ClusterNode>('cluster/nodes', { page: 1, page_size: 200 }),
      api.raw<ClusterLimits>('/admin/cluster/limits'),
      api.raw<ClusterSettings>('/admin/cluster/settings'),
    ]).then(([nodeResult, limitResult, settingsResult]) => {
      if (!active) return;
      const failures: unknown[] = [];
      if (nodeResult.status === 'fulfilled') {
        const list = expectList<ClusterNode>(nodeResult.value, '/admin/cluster/nodes');
        setNodes(list.items);
        setNodeTotal(list.total);
      } else failures.push(nodeResult.reason);
      if (limitResult.status === 'fulfilled') setLimits(limitResult.value);
      else failures.push(limitResult.reason);
      if (settingsResult.status === 'fulfilled') {
        setSettings(settingsResult.value);
        form.setFieldsValue(settingsResult.value);
      } else failures.push(settingsResult.reason);
      setError(failures.length ? failures.map(formatError).join('；') : null);
    }).finally(() => {
      if (active) setLoading(false);
    });
    return () => {
      active = false;
    };
  }, [form, refreshTick]);

  async function saveSettings() {
    let values: ClusterSettings;
    try {
      values = await form.validateFields();
    } catch {
      return;
    }
    setSaving(true);
    try {
      const result = await api.raw<ClusterSettings>('/admin/cluster/settings', {
        method: 'PUT',
        body: values as unknown as JsonRecord,
      });
      setSettings(result);
      feedback.success('集群心跳参数已保存');
    } catch (reason) {
      feedback.error(reason, '保存集群参数失败');
    } finally {
      setSaving(false);
    }
  }

  const nodeColumns: TableColumnsType<ClusterNode> = [
    {
      title: '节点',
      dataIndex: 'id',
      ellipsis: true,
      render: (value: string) => <code>{value}</code>,
    },
    { title: '版本', dataIndex: 'version', width: 110 },
    {
      title: '状态',
      dataIndex: 'status',
      width: 110,
      render: (value?: string) => <Tag color={value === 'online' ? 'green' : value === 'offline' ? 'red' : 'gold'}>{value || '未知'}</Tag>,
    },
    { title: '最后心跳', dataIndex: 'last_seen_at', width: 180, render: (value?: string) => formatDate(value) },
    { title: '启动时间', dataIndex: 'started_at', width: 180, render: (value?: string) => formatDate(value) },
  ];

  return (
    <div>
      <AdminSectionIntro
        title="集群与高可用"
        description="查看节点心跳、数据库锁、设置轮询和 WOPI 状态共享能力，并调整心跳参数。"
        actions={<Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => setRefreshTick((current) => current + 1)}>刷新</Button>}
      />
      {error ? <Alert className="section-alert" type="warning" showIcon message="部分集群接口不可用" description={error} action={<Button size="small" onClick={() => setRefreshTick((current) => current + 1)}>重试</Button>} /> : null}
      <Row gutter={[16, 16]} className="cluster-summary">
        <Col xs={24} lg={8}>
          <Card bordered={false} loading={loading}>
            <Statistic title="可见节点" value={nodeTotal} suffix="个" />
          </Card>
        </Col>
        <Col xs={12} lg={4}>
          <Card bordered={false} loading={loading}>
            <Statistic title="共享数据库" value={limits?.shared_database === true ? '已启用' : '未确认'} />
          </Card>
        </Col>
        <Col xs={12} lg={4}>
          <Card bordered={false} loading={loading}>
            <Statistic title="数据库锁" value={limits?.database_locks === true ? '已启用' : '不可用'} />
          </Card>
        </Col>
        <Col xs={12} lg={4}>
          <Card bordered={false} loading={loading}>
            <Statistic title="设置轮询" value={limits?.settings_polling === true ? '已启用' : '不可用'} />
          </Card>
        </Col>
        <Col xs={12} lg={4}>
          <Card bordered={false} loading={loading}>
            <Statistic title="WOPI 共享" value={limits?.wopi_state_shared === true ? '已启用' : '不可用'} />
          </Card>
        </Col>
      </Row>
      {limits?.note ? <Alert className="admin-help" type="info" showIcon message="能力边界" description={limits.note} /> : null}
      <Table<ClusterNode>
        rowKey="id"
        loading={loading}
        columns={stackColumns(nodeColumns, compact, 0)}
        dataSource={nodes}
        pagination={false}
        locale={{ emptyText: <EmptyBlock description={error ? '加载失败，请重试' : '尚未收到节点心跳'} /> }}
        scroll={compact ? undefined : { x: 780 }}
      />
      <DividerSection />
      <Card
        bordered={false}
        title="心跳与保留参数"
        extra={<Button type="primary" loading={saving} disabled={!settings} onClick={() => void saveSettings()}>保存</Button>}
      >
        <Descriptions size="small" column={1} items={[
          { key: 'prescan', label: '全协议上传预发布扫描', children: limits?.all_protocols_upload_prescan === true ? '已声明支持' : '当前能力未声明' },
        ]} />
        <Form<ClusterSettings> form={form} layout="vertical" requiredMark={false} className="cluster-settings-form">
          <Row gutter={16}>
            <Col xs={24} md={6}>
              <Form.Item label="心跳间隔（秒）" name="heartbeat_seconds" rules={[{ required: true }]}>
                <InputNumber min={1} max={3600} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
            <Col xs={24} md={6}>
              <Form.Item label="离线阈值（秒）" name="offline_seconds" rules={[{ required: true }]}>
                <InputNumber min={2} max={86400} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
            <Col xs={24} md={6}>
              <Form.Item label="设置轮询（秒）" name="poll_seconds" rules={[{ required: true }]}>
                <InputNumber min={1} max={3600} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
            <Col xs={24} md={6}>
              <Form.Item label="节点记录保留（小时）" name="retention_hours" rules={[{ required: true }]}>
                <InputNumber min={1} max={8760} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
          </Row>
        </Form>
      </Card>
    </div>
  );
}

function DividerSection() {
  return <div className="admin-section-divider" />;
}

interface QuotaRow extends JsonRecord {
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

export function QuotaPanel() {
  const compact = useCompact();
  const feedback = useFeedback();
  const { modal } = AntApp.useApp();
  const [rows, setRows] = useState<QuotaRow[]>([]);
  const [total, setTotal] = useState(0);
  const [limitations, setLimitations] = useState<string[]>([]);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [loading, setLoading] = useState(false);
  const [rescanning, setRescanning] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);

  useEffect(() => {
    let active = true;
    setLoading(true);
    api.raw<unknown>('/admin/quota', { query: { page, page_size: pageSize } })
      .then((response) => {
        const list = expectList<QuotaRow>(response, '/admin/quota');
        const responseRecord = asRecord(response);
        if (!active) return;
        setRows(list.items);
        setTotal(list.total);
        setLimitations(Array.isArray(responseRecord.limitations) ? responseRecord.limitations.map(String) : []);
        setError(null);
      })
      .catch((reason) => {
        if (active) setError(formatError(reason));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [page, pageSize, refreshTick]);

  function rescan() {
    modal.confirm({
      title: '重新扫描全部配额？',
      content: '该操作会遍历用户和组可见文件，可能占用较多存储 I/O。工作台只展示后端实际返回状态。',
      okText: '开始重算',
      cancelText: '取消',
      onOk: async () => {
        setRescanning(true);
        try {
          const response = asRecord(await api.rescanQuota());
          feedback.success(`配额重算接口已返回状态：${safeText(response.status || 'ok')}`);
          setRefreshTick((current) => current + 1);
        } catch (reason) {
          feedback.error(reason, '配额重算失败');
          throw reason;
        } finally {
          setRescanning(false);
        }
      },
    });
  }

  const columns: TableColumnsType<QuotaRow> = [
    { title: '类型', dataIndex: 'kind', width: 90, render: (value?: string) => <Tag>{value === 'user' ? '用户' : value === 'group' ? '用户组' : value || '—'}</Tag> },
    {
      title: '名称',
      dataIndex: 'name',
      width: 220,
      render: (value: string | undefined, row) => {
        const displayName = row.display_name?.trim() || value?.trim() || row.key || `#${row.subject_id}`;
        return <span title={value && displayName !== value ? value : undefined}>{displayName}</span>;
      },
    },
    { title: '已用空间', dataIndex: 'bytes', width: 130, render: (value?: number) => formatBytes(Number(value || 0)) },
    { title: '空间额度', dataIndex: 'quota_bytes', width: 130, render: (value?: number) => Number(value || 0) > 0 ? formatBytes(Number(value)) : '不限' },
    { title: '文件数', dataIndex: 'files', width: 110, render: (value?: number) => Number(value || 0).toLocaleString('zh-CN') },
    { title: '文件额度', dataIndex: 'quota_files', width: 110, render: (value?: number) => Number(value || 0) > 0 ? Number(value).toLocaleString('zh-CN') : '不限' },
    { title: '目录数', dataIndex: 'dirs', width: 110, render: (value?: number) => Number(value || 0).toLocaleString('zh-CN') },
    { title: '状态', dataIndex: 'stale', width: 110, render: (value?: boolean) => value ? <Tag color="gold">待刷新</Tag> : <Tag color="green">已统计</Tag> },
    { title: '更新时间', dataIndex: 'updated_at', width: 180, render: (value?: string) => formatDate(value) },
  ];

  return (
    <div>
      <AdminSectionIntro
        title="配额"
        description="查看用户与用户组的空间和文件数用量，并触发后端全量重算。"
        actions={(
          <Space>
            <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => setRefreshTick((current) => current + 1)}>刷新</Button>
            <Button icon={<AppIcon name="scan" size="sm" />} loading={rescanning} onClick={rescan}>重新扫描</Button>
          </Space>
        )}
      />
      {error ? <Alert className="section-alert" type="error" showIcon message="配额接口不可用" description={error} action={<Button size="small" onClick={() => setRefreshTick((current) => current + 1)}>重试</Button>} /> : null}
      {limitations.map((item) => <Alert key={item} className="admin-help" type="info" showIcon message={item} />)}
      <Table<QuotaRow>
        rowKey={(row) => String(row.key || `${row.kind}-${row.subject_id}`)}
        loading={loading}
        columns={stackColumns(columns, compact, 1)}
        dataSource={rows}
        locale={{ emptyText: <EmptyBlock description={error ? '加载失败，请重试' : '暂无配额统计'} /> }}
        pagination={{
          current: page,
          pageSize,
          total,
          showSizeChanger: true,
          showTotal: (count) => `共 ${count} 项`,
          onChange: (nextPage, nextSize) => {
            setPage(nextSize !== pageSize ? 1 : nextPage);
            setPageSize(nextSize);
          },
        }}
        scroll={compact ? undefined : { x: 1100 }}
      />
    </div>
  );
}

interface ImapAccount extends JsonRecord {
  id: string | number;
  name: string;
  host: string;
  port: number;
  tls_mode: 'tls' | 'starttls' | string;
  username: string;
  user_id: number;
  destination: string;
  mailbox: string;
  enabled: boolean;
  interval_seconds: number;
  max_message_bytes: number;
  max_attachments: number;
  allowed_senders?: string;
  uid_validity?: number;
  last_uid?: number;
  last_run_at?: string;
  created_at?: string;
  updated_at?: string;
}

interface ImapRun extends JsonRecord {
  id: string | number;
  account_id: number;
  status: string;
  messages?: number;
  attachments?: number;
  bytes?: number;
  error?: string;
  created_at?: string;
  finished_at?: string;
}

interface ImapForm {
  name: string;
  host: string;
  port: number;
  tls_mode: string;
  username: string;
  password?: string;
  user_id: number;
  destination: string;
  mailbox: string;
  enabled: boolean;
  interval_seconds: number;
  max_message_bytes: number;
  max_attachments: number;
  allowed_senders?: string;
}

export function ImapPanel() {
  const compact = useCompact();
  const feedback = useFeedback();
  const { modal } = AntApp.useApp();
  const [activeTab, setActiveTab] = useState('accounts');
  const [accounts, setAccounts] = useState<ImapAccount[]>([]);
  const [accountTotal, setAccountTotal] = useState(0);
  const [accountLoading, setAccountLoading] = useState(false);
  const [accountError, setAccountError] = useState<string | null>(null);
  const [accountRefresh, setAccountRefresh] = useState(0);
  const [editorOpen, setEditorOpen] = useState(false);
  const [editing, setEditing] = useState<ImapAccount | null>(null);
  const [saving, setSaving] = useState(false);
  const [form] = Form.useForm<ImapForm>();
  const [runningId, setRunningId] = useState<string | null>(null);
  const [runs, setRuns] = useState<ImapRun[]>([]);
  const [runTotal, setRunTotal] = useState(0);
  const [runPage, setRunPage] = useState(1);
  const [runAccount, setRunAccount] = useState<number | undefined>();
  const [runLoading, setRunLoading] = useState(false);
  const [runError, setRunError] = useState<string | null>(null);
  const [runRefresh, setRunRefresh] = useState(0);

  useEffect(() => {
    let active = true;
    setAccountLoading(true);
    api.adminList<ImapAccount>('imap/accounts', { page: 1, page_size: 200 })
      .then((response) => {
        const list = expectList<ImapAccount>(response, '/admin/imap/accounts');
        if (!active) return;
        setAccounts(list.items);
        setAccountTotal(list.total);
        setAccountError(null);
      })
      .catch((reason) => {
        if (active) setAccountError(formatError(reason));
      })
      .finally(() => {
        if (active) setAccountLoading(false);
      });
    return () => {
      active = false;
    };
  }, [accountRefresh]);

  useEffect(() => {
    if (activeTab !== 'runs') return;
    let active = true;
    setRunLoading(true);
    api.adminList<ImapRun>('imap/runs', {
      page: runPage,
      page_size: 50,
      account_id: runAccount,
    })
      .then((response) => {
        const list = expectList<ImapRun>(response, '/admin/imap/runs');
        if (!active) return;
        setRuns(list.items);
        setRunTotal(list.total);
        setRunError(null);
      })
      .catch((reason) => {
        if (active) setRunError(formatError(reason));
      })
      .finally(() => {
        if (active) setRunLoading(false);
      });
    return () => {
      active = false;
    };
  }, [activeTab, runAccount, runPage, runRefresh]);

  function openCreate() {
    setEditing(null);
    form.resetFields();
    form.setFieldsValue({
      port: 993,
      tls_mode: 'tls',
      mailbox: 'INBOX',
      enabled: true,
      interval_seconds: 300,
      max_message_bytes: 25 * 1024 * 1024,
      max_attachments: 32,
    });
    setEditorOpen(true);
  }

  function openEdit(account: ImapAccount) {
    setEditing(account);
    form.resetFields();
    form.setFieldsValue({
      name: account.name,
      host: account.host,
      port: account.port,
      tls_mode: account.tls_mode,
      username: account.username,
      user_id: account.user_id,
      destination: account.destination,
      mailbox: account.mailbox,
      enabled: account.enabled,
      interval_seconds: account.interval_seconds,
      max_message_bytes: account.max_message_bytes,
      max_attachments: account.max_attachments,
      allowed_senders: account.allowed_senders || '',
    });
    setEditorOpen(true);
  }

  async function saveAccount() {
    let values: ImapForm;
    try {
      values = await form.validateFields();
    } catch {
      return;
    }
    const payload: JsonRecord = {
      name: values.name.trim(),
      host: values.host.trim(),
      port: Number(values.port),
      tls_mode: values.tls_mode,
      username: values.username.trim(),
      user_id: Number(values.user_id),
      destination: values.destination.trim(),
      mailbox: values.mailbox.trim(),
      enabled: Boolean(values.enabled),
      interval_seconds: Number(values.interval_seconds),
      max_message_bytes: Number(values.max_message_bytes),
      max_attachments: Number(values.max_attachments),
      allowed_senders: values.allowed_senders?.trim() || '',
    };
    if (values.password) payload.password = values.password;
    setSaving(true);
    try {
      if (editing) {
        await api.adminUpdate('imap/accounts', editing.id, payload);
        feedback.success('IMAP 账户配置已更新');
      } else {
        await api.adminCreate('imap/accounts', payload);
        feedback.success('IMAP 账户配置已创建');
      }
      setEditorOpen(false);
      setAccountRefresh((current) => current + 1);
    } catch (reason) {
      feedback.error(reason, editing ? '更新 IMAP 账户失败' : '创建 IMAP 账户失败');
    } finally {
      setSaving(false);
    }
  }

  async function runAccountNow(account: ImapAccount) {
    setRunningId(String(account.id));
    try {
      const run = await api.adminAction<ImapRun>('imap/accounts', account.id, 'run');
      const status = String(run?.status || '已受理');
      feedback.info(`IMAP 入库任务已提交，当前状态：${status}。请查看运行记录确认结果。`);
      setRunRefresh((current) => current + 1);
      setActiveTab('runs');
      setRunAccount(account.id === undefined ? undefined : Number(account.id));
      setRunPage(1);
      setAccountRefresh((current) => current + 1);
    } catch (reason) {
      feedback.error(reason, '提交 IMAP 入库任务失败');
    } finally {
      setRunningId(null);
    }
  }

  function removeAccount(account: ImapAccount) {
    modal.confirm({
      title: `删除 IMAP 账户“${account.name}”？`,
      content: '正在执行的任务会阻止删除；已有附件的处理记录仍由后端数据库保留。',
      okText: '删除',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.adminDelete('imap/accounts', account.id);
          feedback.success('IMAP 账户已删除');
          setAccountRefresh((current) => current + 1);
        } catch (reason) {
          feedback.error(reason, '删除 IMAP 账户失败');
          throw reason;
        }
      },
    });
  }

  const accountColumns: TableColumnsType<ImapAccount> = [
    {
      title: '账户',
      key: 'account',
      render: (_value, account) => (
        <div>
          <strong>{account.name}</strong>
          <div className="muted small mono">{account.username}@{account.host}:{account.port}</div>
        </div>
      ),
    },
    {
      title: 'TLS',
      dataIndex: 'tls_mode',
      width: 100,
      render: (value: string) => <Tag color="blue">{value}</Tag>,
    },
    {
      title: '目标',
      key: 'destination',
      width: 240,
      render: (_value, account) => (
        <div>
          <div className="mono">{account.destination}</div>
          <small className="muted">用户 #{account.user_id} · {account.mailbox}</small>
        </div>
      ),
    },
    {
      title: '轮询',
      dataIndex: 'interval_seconds',
      width: 110,
      render: (value: number) => `${Number(value || 0)} 秒`,
    },
    {
      title: '状态',
      key: 'status',
      width: 140,
      render: (_value, account) => (
        <Space direction="vertical" size={0}>
          <Tag color={account.enabled ? 'green' : undefined}>{account.enabled ? '自动轮询' : '已停用'}</Tag>
          <small className="muted">{account.last_run_at ? `上次 ${formatDate(account.last_run_at)}` : '尚未运行'}</small>
        </Space>
      ),
    },
    {
      title: '',
      width: 140,
      fixed: 'right',
      align: 'right',
      render: (_value, account) => (
        <Space size={0}>
          <Tooltip title="立即入库">
            <Button
              type="text"
              icon={<AppIcon name="play" size="sm" />}
              loading={runningId === String(account.id)}
              aria-label="立即运行 IMAP 入库"
              onClick={() => void runAccountNow(account)}
            />
          </Tooltip>
          <Tooltip title="编辑"><Button type="text" icon={<AppIcon name="edit" size="sm" />} aria-label="编辑 IMAP 账户" onClick={() => openEdit(account)} /></Tooltip>
          <Tooltip title="删除"><Button type="text" danger icon={<AppIcon name="trash" size="sm" />} aria-label="删除 IMAP 账户" onClick={() => removeAccount(account)} /></Tooltip>
        </Space>
      ),
    },
  ];

  const runColumns: TableColumnsType<ImapRun> = [
    { title: 'ID', dataIndex: 'id', width: 90 },
    { title: '账户', dataIndex: 'account_id', width: 100 },
    {
      title: '状态',
      dataIndex: 'status',
      width: 120,
      render: (value: string) => (
        <Tag color={value === 'success' ? 'green' : value === 'failed' ? 'red' : value === 'running' ? 'blue' : 'gold'}>
          {value || '未知'}
        </Tag>
      ),
    },
    { title: '邮件', dataIndex: 'messages', width: 90 },
    { title: '附件', dataIndex: 'attachments', width: 90 },
    { title: '字节数', dataIndex: 'bytes', width: 120, render: (value?: number) => formatBytes(Number(value || 0)) },
    { title: '开始时间', dataIndex: 'created_at', width: 180, render: (value?: string) => formatDate(value) },
    { title: '完成时间', dataIndex: 'finished_at', width: 180, render: (value?: string) => formatDate(value) },
    { title: '错误', dataIndex: 'error', ellipsis: true, render: (value?: string) => value || '—' },
  ];

  return (
    <div>
      <AdminSectionIntro
        title="IMAP 邮件附件入库"
        description="配置 TLS 邮箱轮询、发件人白名单与目标目录。手动运行只代表任务已排队，入库结果以运行记录为准。"
        actions={(
          <Space>
            <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => {
              setAccountRefresh((current) => current + 1);
              setRunRefresh((current) => current + 1);
            }}>刷新</Button>
            <Button type="primary" icon={<AppIcon name="plus" size="sm" />} onClick={openCreate}>新建账户</Button>
          </Space>
        )}
      />
      <Tabs
        activeKey={activeTab}
        onChange={setActiveTab}
        items={[
          {
            key: 'accounts',
            label: '邮箱账户',
            children: (
              <>
                {accountError ? <Alert className="section-alert" type="error" showIcon message="IMAP 账户接口不可用" description={accountError} action={<Button size="small" onClick={() => setAccountRefresh((current) => current + 1)}>重试</Button>} /> : null}
                <div className="table-toolbar">
                  <span className="table-toolbar-note">共 {accountTotal} 个账户；密码只写不读</span>
                </div>
                <Table<ImapAccount>
                  rowKey={(account) => String(account.id)}
                  loading={accountLoading}
                  columns={stackColumns(accountColumns, compact, 0)}
                  dataSource={accounts}
                  pagination={false}
                  locale={{ emptyText: <EmptyBlock description={accountError ? '加载失败，请重试' : '尚未配置 IMAP 入库账户'} /> }}
                  scroll={compact ? undefined : { x: 1040 }}
                />
              </>
            ),
          },
          {
            key: 'runs',
            label: '运行记录',
            children: (
              <>
                <div className="table-toolbar">
                  <Select
                    allowClear
                    placeholder="全部账户"
                    value={runAccount}
                    onChange={(value) => {
                      setRunAccount(value);
                      setRunPage(1);
                    }}
                    options={accounts.map((account) => ({ value: Number(account.id), label: `${account.name} (#${account.id})` }))}
                    style={{ minWidth: 220 }}
                  />
                  <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => setRunRefresh((current) => current + 1)}>刷新</Button>
                </div>
                {runError ? <Alert className="section-alert" type="error" showIcon message="IMAP 运行记录接口不可用" description={runError} action={<Button size="small" onClick={() => setRunRefresh((current) => current + 1)}>重试</Button>} /> : null}
                <Table<ImapRun>
                  rowKey={(run) => String(run.id)}
                  loading={runLoading}
                  columns={stackColumns(runColumns, compact, 2)}
                  dataSource={runs}
                  locale={{ emptyText: <EmptyBlock description={runError ? '加载失败，请重试' : '暂无 IMAP 入库运行记录'} /> }}
                  pagination={{
                    current: runPage,
                    pageSize: 50,
                    total: runTotal,
                    showSizeChanger: false,
                    onChange: setRunPage,
                  }}
                  scroll={compact ? undefined : { x: 1100 }}
                />
              </>
            ),
          },
        ]}
      />

      <Modal
        rootClassName="admin-modal"
        open={editorOpen}
        title={editing ? '编辑 IMAP 入库账户' : '新建 IMAP 入库账户'}
        okText={editing ? '保存' : '创建'}
        cancelText="取消"
        width={860}
        confirmLoading={saving}
        onOk={() => void saveAccount()}
        onCancel={() => setEditorOpen(false)}
      >
        <Form<ImapForm> form={form} layout="vertical" requiredMark={false}>
          <Row gutter={16}>
            <Col xs={24} md={12}>
              <Form.Item label="显示名称" name="name" rules={[{ required: true, message: '请输入名称' }]}>
                <Input maxLength={255} />
              </Form.Item>
            </Col>
            <Col xs={24} md={6}>
              <Form.Item label="IMAP 主机" name="host" rules={[{ required: true, message: '请输入主机名' }]}>
                <Input placeholder="imap.example.com" />
              </Form.Item>
            </Col>
            <Col xs={12} md={3}>
              <Form.Item label="端口" name="port" rules={[{ required: true }]}>
                <InputNumber min={1} max={65535} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
            <Col xs={12} md={3}>
              <Form.Item label="TLS 模式" name="tls_mode" rules={[{ required: true }]}>
                <Select options={[{ value: 'tls', label: 'TLS' }, { value: 'starttls', label: 'STARTTLS' }]} />
              </Form.Item>
            </Col>
          </Row>
          <Row gutter={16}>
            <Col xs={24} md={12}>
              <Form.Item label="邮箱账号" name="username" rules={[{ required: true }]}>
                <Input autoComplete="username" />
              </Form.Item>
            </Col>
            <Col xs={24} md={12}>
              <Form.Item
                label={editing ? '新密码 / 应用密码（留空保留）' : '密码 / 应用密码'}
                name="password"
                rules={editing ? [] : [{ required: true, message: '首次配置必须提供密码' }]}
              >
                <Input.Password autoComplete="new-password" />
              </Form.Item>
            </Col>
          </Row>
          <Row gutter={16}>
            <Col xs={24} md={7}>
              <Form.Item label="目标用户 ID" name="user_id" rules={[{ required: true }]}>
                <InputNumber min={1} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
            <Col xs={24} md={10}>
              <Form.Item label="虚拟目标目录" name="destination" rules={[{ required: true, message: '请输入完整虚拟路径' }]}>
                <Input className="mono" placeholder="/home/username/inbox-attachments" />
              </Form.Item>
            </Col>
            <Col xs={24} md={7}>
              <Form.Item label="邮箱文件夹" name="mailbox" rules={[{ required: true }]}>
                <Input placeholder="INBOX" />
              </Form.Item>
            </Col>
          </Row>
          <Row gutter={16}>
            <Col xs={12} md={6}>
              <Form.Item label="轮询间隔（秒）" name="interval_seconds" rules={[{ required: true }]}>
                <InputNumber min={60} max={86400} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
            <Col xs={12} md={6}>
              <Form.Item label="单邮件上限（字节）" name="max_message_bytes" rules={[{ required: true }]}>
                <InputNumber min={1} max={100 * 1024 * 1024} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
            <Col xs={12} md={6}>
              <Form.Item label="附件数上限" name="max_attachments" rules={[{ required: true }]}>
                <InputNumber min={1} max={128} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
            <Col xs={12} md={6}>
              <Form.Item label="自动轮询" name="enabled" valuePropName="checked">
                <Switch />
              </Form.Item>
            </Col>
          </Row>
          <Form.Item label="允许发件人" name="allowed_senders" extra="逗号分隔的邮箱地址；留空由后端默认策略处理">
            <Input placeholder="user@example.com, notices@example.com" />
          </Form.Item>
        </Form>
      </Modal>
    </div>
  );
}
