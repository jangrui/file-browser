import { useState } from 'react';
import {
  App as AntApp,
  Alert,
  Button,
  DatePicker,
  Form,
  Grid,
  Input,
  InputNumber,
  Modal,
  Select,
  Space,
  Switch,
  Table,
  Tabs,
  Tag,
  Tooltip,
  Typography,
} from 'antd';
import type { TableColumnsType } from 'antd';
import dayjs, { type Dayjs } from 'dayjs';
import { api, expectList } from '../api/client';
import { EmptyBlock, PageHeading } from '../components/Common';
import { AppIcon } from '../components/ui/AppIcon';
import { CopyButton } from '../components/ui/CopyButton';
import { useAsyncResource } from '../hooks/useAsyncResource';
import { useClipboard } from '../hooks/useClipboard';
import { useFeedback } from '../hooks/useFeedback';
import type { ShareRecord } from '../types';
import { formatDate, normalizePath } from '../utils';
import '../styles/pages-lists.css';

interface ShareRow extends ShareRecord {
  id: string;
  name: string;
  path: string;
  mode: 'read_only' | 'upload' | 'read_write';
  max_downloads: number;
  downloads: number;
  has_password?: boolean;
  require_otp?: boolean;
  emails?: string;
  ip_rules?: string;
  url?: string;
  token?: string;
  expires_at?: string | null;
}

interface InternalShareRow {
  id: number;
  owner_username?: string;
  source_path: string;
  target_path: string;
  name: string;
  target: string;
  target_id?: number;
  is_dir?: boolean;
  created_at?: string;
}

interface ShareFormValues {
  path: string;
  mode: 'read_only' | 'upload' | 'read_write';
  password?: string;
  expires_at?: Dayjs;
  max_downloads?: number;
  ip_rules?: string;
  emails?: string;
  require_otp?: boolean;
}

const modeLabels = {
  read_only: '仅查看与下载',
  upload: '可上传',
  read_write: '可读写',
};

function shareUrl(record: ShareRow): string {
  if (record.url) return record.url;
  if (record.token) return `${window.location.origin}/s/${encodeURIComponent(record.token)}`;
  return '';
}

export default function SharesPage() {
  const feedback = useFeedback();
  const { copy } = useClipboard();
  const { modal } = AntApp.useApp();
  const [form] = Form.useForm<ShareFormValues>();
  const [activeTab, setActiveTab] = useState<'public' | 'internal'>('public');
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [query, setQuery] = useState('');
  const [editorOpen, setEditorOpen] = useState(false);
  const [editing, setEditing] = useState<ShareRow | null>(null);
  const [saving, setSaving] = useState(false);
  // 窄屏不做横向滚动：次要列并入首列下方。
  const compact = Grid.useBreakpoint().md === false;

  const publicRes = useAsyncResource(
    async () => {
      const response = await api.shares({ q: query.trim() || undefined, page, page_size: pageSize });
      return expectList<ShareRow>(response, '/shares');
    },
    {
      initialData: { items: [] as ShareRow[], total: 0 },
      immediate: activeTab === 'public',
      deps: [activeTab, page, pageSize, query],
    },
  );

  const internalRes = useAsyncResource(
    async () => {
      const response = await api.internalShares({ page, page_size: pageSize });
      return expectList<InternalShareRow>(response, '/shares/internal');
    },
    {
      initialData: { items: [] as InternalShareRow[], total: 0 },
      immediate: activeTab === 'internal',
      deps: [activeTab, page, pageSize],
    },
  );

  function reloadActive() {
    if (activeTab === 'public') void publicRes.reload();
    else void internalRes.reload();
  }

  function openCreate() {
    setEditing(null);
    form.resetFields();
    form.setFieldsValue({ mode: 'read_only', max_downloads: 0, require_otp: false });
    setEditorOpen(true);
  }

  function openEdit(row: ShareRow) {
    setEditing(row);
    form.setFieldsValue({
      path: row.path,
      mode: row.mode,
      max_downloads: row.max_downloads || 0,
      ip_rules: row.ip_rules || '',
      emails: row.emails || '',
      require_otp: Boolean(row.require_otp),
      expires_at: row.expires_at ? dayjs(row.expires_at) : undefined,
    });
    setEditorOpen(true);
  }

  async function saveShare() {
    let values: ShareFormValues;
    try {
      values = await form.validateFields();
    } catch {
      return;
    }
    const emails = (values.emails || '').split(/[,;\n]/).map((value) => value.trim()).filter(Boolean);
    if (values.require_otp && !emails.length) {
      feedback.error(new Error('启用邮箱验证码时，必须填写邮箱白名单'), '配置不完整');
      return;
    }
    const payload: Record<string, unknown> = {
      mode: values.mode,
      max_downloads: values.max_downloads || 0,
      ip_rules: values.ip_rules?.trim() || '',
      emails,
      require_otp: Boolean(values.require_otp),
    };
    if (values.password?.trim()) payload.password = values.password.trim();
    if (values.expires_at) payload.expires_at = values.expires_at.toISOString();
    else payload.clear_expires = true;
    if (!values.ip_rules?.trim()) payload.clear_ip_rules = true;
    if (!emails.length) payload.clear_emails = true;
    if (!values.max_downloads) payload.clear_downloads = true;
    setSaving(true);
    try {
      if (editing) {
        await api.updateShare(editing.id, payload);
        feedback.success('分享策略已更新');
      } else {
        const result = (await api.createShare({ ...payload, path: normalizePath(values.path) })) as ShareRow;
        const url = shareUrl(result);
        feedback.success('公开链接已创建');
        if (url) {
          modal.info({
            title: '公开链接已生成',
            width: 620,
            content: (
              <Space direction="vertical" className="share-link-result">
                <Typography.Text type="secondary">链接内含访问凭据，请通过可信渠道发送。</Typography.Text>
                <Input value={url} readOnly />
                <CopyButton text={url} successMessage="链接已复制" label="复制链接" />
              </Space>
            ),
            okText: '关闭',
          });
        }
      }
      setEditorOpen(false);
      await publicRes.reload();
    } catch (reason) {
      feedback.error(reason, editing ? '更新分享失败' : '创建分享失败');
    } finally {
      setSaving(false);
    }
  }

  function removeShare(row: ShareRow) {
    modal.confirm({
      title: '撤销这个公开链接？',
      content: '撤销后，现有访问会话也将失效。',
      okText: '撤销',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.deleteShare(row.id);
          feedback.success('公开链接已撤销');
          await publicRes.reload();
        } catch (error) {
          feedback.error(error, '撤销分享失败');
          throw error;
        }
      },
    });
  }

  function removeInternal(row: InternalShareRow) {
    modal.confirm({
      title: '取消内部共享？',
      content: `将删除目标副本：${row.target_path}`,
      okText: '取消共享',
      okButtonProps: { danger: true },
      cancelText: '保留',
      onOk: async () => {
        try {
          await api.unshare(row.id);
          feedback.success('内部共享已取消');
          await internalRes.reload();
        } catch (error) {
          feedback.error(error, '取消内部共享失败');
          throw error;
        }
      },
    });
  }

  const securityTags = (row: ShareRow) => (
    <Space size={[4, 4]} wrap>
      {row.has_password ? <Tag color="blue">密码</Tag> : null}
      {row.require_otp ? <Tag color="purple">邮箱验证</Tag> : null}
      {!row.has_password && !row.require_otp ? <span className="muted">无额外验证</span> : null}
    </Space>
  );
  const downloadText = (row: ShareRow) => `${row.downloads || 0} / ${row.max_downloads || '不限'}`;
  const expiryText = (value?: string | null) => (value ? formatDate(value) : '永久有效');

  const publicActions = (row: ShareRow) => {
    const url = shareUrl(row);
    return (
      <Space size={2}>
        <Tooltip title={url ? '复制链接' : '暂无可复制的分享链接'}>
          <Button
            type="text"
            icon={<AppIcon name="copy" size="sm" />}
            aria-label="复制公开链接"
            disabled={!url}
            onClick={() => void copy(url, '链接已复制')}
          />
        </Tooltip>
        <Button
          type="text"
          icon={<AppIcon name="edit" size="sm" />}
          aria-label="编辑分享策略"
          onClick={() => openEdit(row)}
        />
        <Button
          type="text"
          danger
          icon={<AppIcon name="trash" size="sm" />}
          aria-label="撤销公开链接"
          onClick={() => removeShare(row)}
        />
      </Space>
    );
  };

  const publicColumns: TableColumnsType<ShareRow> = [
    {
      title: '分享项目',
      dataIndex: 'name',
      render: (_value, row) => (
        <div className="entity-cell">
          <span className="entity-icon"><AppIcon name="link" size="md" /></span>
          <div>
            <strong>{row.name || row.path}</strong>
            <small>{row.path}</small>
            {compact ? (
              <>
                <div className="list-row-meta">
                  <Tag>{modeLabels[row.mode] || row.mode}</Tag>
                  {securityTags(row)}
                </div>
                <div className="list-row-meta">下载 {downloadText(row)} · 有效期 {expiryText(row.expires_at)}</div>
                <div className="list-row-actions">{publicActions(row)}</div>
              </>
            ) : null}
          </div>
        </div>
      ),
    },
    {
      title: '权限',
      dataIndex: 'mode',
      width: 130,
      render: (value: keyof typeof modeLabels) => <Tag>{modeLabels[value] || value}</Tag>,
    },
    {
      title: '安全',
      key: 'security',
      width: 180,
      render: (_value, row) => securityTags(row),
    },
    {
      title: '下载次数',
      key: 'downloads',
      width: 120,
      render: (_value, row) => downloadText(row),
    },
    {
      title: '有效期',
      dataIndex: 'expires_at',
      width: 170,
      render: (value?: string | null) => expiryText(value),
    },
    {
      title: '操作',
      key: 'actions',
      width: 180,
      render: (_value, row) => publicActions(row),
    },
  ];

  const targetLabel = (value: string) => (value === 'group' ? '用户组' : value === 'user' ? '指定用户' : '公共空间');
  const internalAction = (row: InternalShareRow) => (
    <Button type="text" danger icon={<AppIcon name="trash" size="sm" />} onClick={() => removeInternal(row)}>
      取消共享
    </Button>
  );

  const internalColumns: TableColumnsType<InternalShareRow> = compact ? [
    {
      title: '共享记录',
      key: 'record',
      render: (_value, row) => (
        <div className="list-record">
          <strong>{row.source_path}</strong>
          <div className="list-row-meta">目标：{row.target_path}</div>
          <div className="list-row-meta">{targetLabel(row.target)} · {formatDate(row.created_at)}</div>
          <div className="list-row-actions">{internalAction(row)}</div>
        </div>
      ),
    },
  ] : [
    { title: '来源', dataIndex: 'source_path', ellipsis: true },
    { title: '目标', dataIndex: 'target_path', ellipsis: true },
    {
      title: '类型',
      dataIndex: 'target',
      width: 110,
      render: (value: string) => targetLabel(value),
    },
    {
      title: '创建时间',
      dataIndex: 'created_at',
      width: 170,
      render: (value?: string) => formatDate(value),
    },
    {
      title: '',
      key: 'actions',
      width: 130,
      render: (_value, row) => internalAction(row),
    },
  ];

  return (
    <div className="page-body fb-page-enter lists-page">
      <PageHeading
        title="分享管理"
        actions={(
          <Space>
            <Button icon={<AppIcon name="refresh" size="sm" />} onClick={reloadActive}>刷新</Button>
            <Button type="primary" icon={<AppIcon name="plus" size="sm" />} onClick={openCreate}>新建公开链接</Button>
          </Space>
        )}
      />
      <section className="content-card">
        <Tabs
          activeKey={activeTab}
          onChange={(key) => {
            setActiveTab(key as 'public' | 'internal');
            setPage(1);
          }}
          items={[
            {
              key: 'public',
              label: '公开链接',
              children: (
                <>
                  <div className="table-toolbar">
                    <Input.Search
                      allowClear
                      prefix={<AppIcon name="search" size="sm" />}
                      placeholder="搜索名称或路径"
                      onSearch={(value) => {
                        setQuery(value);
                        setPage(1);
                      }}
                    />
                  </div>
                  {publicRes.error ? (
                    <Alert
                      className="section-alert"
                      type="error"
                      showIcon
                      message="暂时无法加载公开分享"
                      description={publicRes.error}
                      action={<Button size="small" onClick={() => void publicRes.reload()}>重试</Button>}
                    />
                  ) : null}
                  <Table<ShareRow>
                    rowKey="id"
                    loading={publicRes.loading}
                    columns={compact ? publicColumns.slice(0, 1) : publicColumns}
                    dataSource={publicRes.data.items}
                    locale={{ emptyText: <EmptyBlock description={publicRes.loading ? '正在加载' : publicRes.error ? '加载失败' : query.trim() ? '没有匹配的公开链接' : '尚未创建公开链接'} /> }}
                    pagination={{
                      current: page,
                      pageSize,
                      total: publicRes.data.total,
                      showSizeChanger: true,
                      onChange: (nextPage, nextSize) => {
                        setPage(nextSize !== pageSize ? 1 : nextPage);
                        setPageSize(nextSize);
                      },
                    }}
                    tableLayout={compact ? 'fixed' : undefined}
                    scroll={compact ? undefined : { x: 860 }}
                  />
                </>
              ),
            },
            {
              key: 'internal',
              label: '内部共享',
              children: (
                <>
                  {internalRes.error ? (
                    <Alert
                      className="section-alert"
                      type="error"
                      showIcon
                      message="暂时无法加载内部共享"
                      description={internalRes.error}
                      action={<Button size="small" onClick={() => void internalRes.reload()}>重试</Button>}
                    />
                  ) : null}
                  <Table<InternalShareRow>
                    rowKey="id"
                    loading={internalRes.loading}
                    columns={internalColumns}
                    dataSource={internalRes.data.items}
                    locale={{ emptyText: <EmptyBlock description={internalRes.loading ? '正在加载' : internalRes.error ? '加载失败' : '暂无内部共享记录'} /> }}
                    pagination={{
                      current: page,
                      pageSize,
                      total: internalRes.data.total,
                      showSizeChanger: true,
                      onChange: (nextPage, nextSize) => {
                        setPage(nextSize !== pageSize ? 1 : nextPage);
                        setPageSize(nextSize);
                      },
                    }}
                    tableLayout={compact ? 'fixed' : undefined}
                    scroll={compact ? undefined : { x: 760 }}
                  />
                </>
              ),
            },
          ]}
        />
      </section>

      <Modal
        open={editorOpen}
        width={720}
        className="lists-modal"
        title={editing ? '编辑公开链接策略' : '新建公开链接'}
        okText={editing ? '保存策略' : '创建链接'}
        cancelText="取消"
        confirmLoading={saving}
        onOk={() => void saveShare()}
        onCancel={() => setEditorOpen(false)}
      >
        <Form<ShareFormValues> form={form} layout="vertical" requiredMark={false}>
          <Form.Item
            label="分享路径"
            name="path"
            rules={[{ required: !editing, message: '请输入要分享的完整虚拟路径' }]}
          >
            <Input disabled={Boolean(editing)} placeholder="/home/username/project/data.csv" />
          </Form.Item>
          <div className="form-grid">
            <Form.Item label="访问权限" name="mode" rules={[{ required: true }]}>
              <Select options={[
                { value: 'read_only', label: '只读：查看与下载' },
                { value: 'upload', label: '可上传：查看与上传' },
                { value: 'read_write', label: '读写：查看、上传、删除与整理' },
              ]} />
            </Form.Item>
            <Form.Item label="下载次数上限" name="max_downloads" extra="0 表示不限制">
              <InputNumber min={0} precision={0} style={{ width: '100%' }} />
            </Form.Item>
          </div>
          <div className="form-grid">
            <Form.Item label="过期时间" name="expires_at" extra="留空表示长期有效；治理策略可能强制最大期限">
              <DatePicker showTime popupClassName="share-expire-popup" style={{ width: '100%' }} />
            </Form.Item>
            <Form.Item label="访问密码" name="password" extra={editing ? '留空表示不修改现有密码' : '可选；管理员可强制要求'}>
              <Input.Password autoComplete="new-password" />
            </Form.Item>
          </div>
          <Form.Item label="允许的 IP / CIDR" name="ip_rules" extra="多个值用逗号、分号或换行分隔；留空不限制">
            <Input.TextArea rows={2} placeholder="192.0.2.0/24, 198.51.100.10" />
          </Form.Item>
          <Form.Item label="邮箱白名单" name="emails" extra="启用邮箱验证码时必填；多个邮箱用逗号、分号或换行分隔">
            <Input.TextArea rows={2} placeholder="member@example.com" />
          </Form.Item>
          <Form.Item label="要求邮箱验证码" name="require_otp" valuePropName="checked">
            <Switch />
          </Form.Item>
        </Form>
      </Modal>
    </div>
  );
}
