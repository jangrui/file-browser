import { useCallback, useEffect, useState } from 'react';
import { Alert, Button, Drawer, Form, Input, InputNumber, Modal, Select, Space, Switch, Table, Tag, Typography } from 'antd';
import { api } from '../../api/client';
import { EmptyBlock, PageHeading } from '../../components/Common';
import { AppIcon } from '../../components/ui/AppIcon';
import { useFeedback } from '../../hooks/useFeedback';
import type { JsonRecord } from '../../types';
import { formatBytes, formatDate } from '../../utils';
import { stackColumns, useCompact } from './common';

interface ExchangeJob extends JsonRecord {
  id: number;
  name: string;
  enabled: boolean;
  source_user_id: number;
  source_root: string;
  target_base_url: string;
  target_root: string;
  cron?: string;
  chunk_size: number;
  rate_limit: number;
  cleanup_enabled: boolean;
  retention_days: number;
  last_status?: string;
  has_key: boolean;
}

interface ExchangeRun extends JsonRecord {
  id: number;
  status: string;
  verified_items: number;
  total_items: number;
  created_at: string;
  message?: string;
}

interface ExchangeItem extends JsonRecord {
  id: number;
  source_path: string;
  target_path: string;
  size: number;
  verified: boolean;
  sha256: string;
  error?: string;
}

const labels: Record<string, string> = {
  pending: '等待', running: '归集中', succeeded: '成功', partial: '部分失败',
  failed: '失败', canceled: '已取消', verified: '已校验', deleted: '已清理', skipped: '未变化',
};

function statusTag(status?: string) {
  const color = status === 'succeeded' || status === 'verified' ? 'success'
    : status === 'failed' || status === 'partial' ? 'error' : status === 'running' ? 'processing' : 'default';
  return <Tag color={color}>{status ? labels[status] || status : '尚未执行'}</Tag>;
}

export default function DataExchangePanel() {
  const feedback = useFeedback();
  const compact = useCompact();
  const [historyLoading, setHistoryLoading] = useState(false);
  const [jobs, setJobs] = useState<ExchangeJob[]>([]);
  const [users, setUsers] = useState<Array<{ value: number; label: string }>>([]);
  const [loading, setLoading] = useState(false);
  const [editing, setEditing] = useState<ExchangeJob | null | undefined>();
  const [saving, setSaving] = useState(false);
  const [selected, setSelected] = useState<ExchangeJob | null>(null);
  const [runs, setRuns] = useState<ExchangeRun[]>([]);
  const [items, setItems] = useState<ExchangeItem[]>([]);
  const [selectedRun, setSelectedRun] = useState<number>();
  const [error, setError] = useState<string>();
  const [form] = Form.useForm<JsonRecord>();
  const cleanup = Form.useWatch('cleanup_enabled', form);

  const refresh = useCallback(async () => {
    setLoading(true);
    try {
      const result = await api.adminList<ExchangeJob>('data-exchange/jobs/');
      setJobs(result.items);
      setError(undefined);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : String(reason));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void refresh();
    void api.adminList<JsonRecord>('users', { page_size: 1000 }).then((result) => {
      setUsers(result.items.map((user) => ({ value: Number(user.id), label: String(user.display_name || user.username) })));
    }).catch(() => undefined);
    const timer = window.setInterval(() => void refresh(), 10000);
    return () => window.clearInterval(timer);
  }, [refresh]);

  function edit(job: ExchangeJob | null) {
    form.resetFields();
    form.setFieldsValue(job ? { ...job, api_key: undefined } : {
      enabled: true, chunk_size: 16 * 1024 * 1024, rate_limit: 0,
      cleanup_enabled: false, retention_days: 30, cron: '',
    });
    setEditing(job);
  }

  async function save() {
    let values: JsonRecord;
    try { values = await form.validateFields(); } catch { return; }
    setSaving(true);
    try {
      if (!values.api_key) delete values.api_key;
      if (editing) await api.adminUpdate('data-exchange/jobs', editing.id, values);
      else await api.adminCreate('data-exchange/jobs/', values);
      setEditing(undefined);
      feedback.success('归集任务已保存');
      await refresh();
    } catch (reason) {
      feedback.error(reason, '保存归集任务失败');
    } finally { setSaving(false); }
  }

  async function run(job: ExchangeJob) {
    try {
      await api.adminAction('data-exchange/jobs', job.id, 'run');
      feedback.success('归集任务已提交');
      await refresh();
    } catch (reason) { feedback.error(reason, '启动归集失败'); }
  }

  async function history(job: ExchangeJob) {
    setSelected(job); setSelectedRun(undefined); setItems([]);
    setHistoryLoading(true);
    try { setRuns((await api.adminList<ExchangeRun>(`data-exchange/jobs/${job.id}/runs`)).items); }
    catch (reason) { feedback.error(reason, '读取归集记录失败'); }
    finally { setHistoryLoading(false); }
  }

  async function retry(runId: number) {
    try {
      await api.raw(`/admin/data-exchange/runs/${runId}/retry`, { method: 'POST' });
      feedback.success('已重新入队，保留既有上传断点');
      if (selected) await history(selected);
    } catch (reason) { feedback.error(reason, '重试归集失败'); }
  }

  async function details(runId: number) {
    try {
      setItems((await api.adminList<ExchangeItem>(`data-exchange/runs/${runId}/items`)).items);
      setSelectedRun(runId);
    } catch (reason) { feedback.error(reason, '读取校验清单失败'); }
  }

  return (
    <div>
      <PageHeading
        level="section"
        title="数据归集"
        description="将个人或用户组数据归集到另一实例，保存文件版本与完整性校验回执。"
        actions={(
          <Space>
            <Button icon={<AppIcon name="refresh" size="sm" />} loading={loading} onClick={() => void refresh()}>刷新</Button>
            <Button type="primary" icon={<AppIcon name="plus" size="sm" />} onClick={() => edit(null)}>新建归集任务</Button>
          </Space>
        )}
      />
      {error ? <Alert type="error" showIcon message="无法读取归集任务" description={error} className="section-alert" action={<Button size="small" onClick={() => void refresh()}>重试</Button>} /> : null}
      <Table<ExchangeJob>
        rowKey="id"
        dataSource={jobs}
        loading={loading}
        scroll={compact ? undefined : { x: 1050 }}
        locale={{ emptyText: <EmptyBlock description={error ? '加载失败，请重试' : '尚未创建归集任务'} /> }}
        columns={stackColumns<ExchangeJob>([
          { title: '任务', dataIndex: 'name', width: 160, render: (_, job) => <Space direction="vertical" size={2}><strong>{job.name}</strong><Tag>{job.enabled ? '已启用' : '已停用'}</Tag></Space> },
          { title: '来源', dataIndex: 'source_root', width: 230, ellipsis: true },
          { title: '归档位置', width: 260, ellipsis: true, render: (_, job) => <span title={`${job.target_base_url}${job.target_root}`}>{job.target_base_url}<br />{job.target_root}</span> },
          { title: '最近结果', dataIndex: 'last_status', width: 120, render: statusTag },
          { title: '计划（UTC）', dataIndex: 'cron', width: 140, render: (value) => value || '手动执行' },
          { title: '操作', width: 240, render: (_, job) => <Space wrap><Button size="small" onClick={() => edit(job)}>编辑</Button><Button size="small" disabled={!job.enabled} onClick={() => void run(job)}>立即归集</Button><Button size="small" onClick={() => void history(job)}>记录</Button></Space> },
        ], compact)}
      />
      <Modal
        rootClassName="admin-modal"
        title={editing ? '编辑归集任务' : '新建归集任务'}
        open={editing !== undefined}
        onCancel={() => setEditing(undefined)}
        onOk={() => void save()}
        confirmLoading={saving}
        width={720}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" requiredMark={false}>
          <Form.Item name="name" label="任务名称" rules={[{ required: true }]}><Input maxLength={128} /></Form.Item>
          <Form.Item name="source_user_id" label="来源用户" rules={[{ required: true }]} extra="归集始终使用该用户当前拥有的文件权限。"><Select showSearch optionFilterProp="label" options={users} /></Form.Item>
          <Form.Item name="source_root" label="来源目录" rules={[{ required: true }]}><Input placeholder="/home/username/project" /></Form.Item>
          <Form.Item name="target_base_url" label="目标文件服务地址" rules={[{ required: true }]}><Input placeholder="https://files-archive.example.com" /></Form.Item>
          <Form.Item name="target_root" label="目标用户的归档目录" rules={[{ required: true }]}><Input placeholder="/home/user/received" /></Form.Item>
          <Form.Item name="api_key" label="目标用户 API Key" rules={editing?.has_key ? [] : [{ required: true }]} extra={editing?.has_key ? '已保存凭据；留空保留，输入新值可替换。' : '使用目标用户创建的受限 API Key。保存后不再显示。'}><Input.Password autoComplete="new-password" /></Form.Item>
          <Form.Item name="cron" label="定时计划（Cron，UTC）" extra="留空表示手动执行。例如 0 18 * * * 表示北京时间每天 02:00。"><Input placeholder="0 18 * * *" /></Form.Item>
          <Space wrap align="start">
            <Form.Item name="chunk_size" label="传输分片（字节）"><InputNumber min={65536} max={64 * 1024 * 1024} precision={0} style={{ width: 180 }} /></Form.Item>
            <Form.Item name="rate_limit" label="传输限速（字节/秒，0 不限）"><InputNumber min={0} precision={0} style={{ width: 210 }} /></Form.Item>
            <Form.Item name="enabled" label="启用" valuePropName="checked"><Switch /></Form.Item>
          </Space>
          <Form.Item name="cleanup_enabled" label="归集后回收来源" valuePropName="checked" extra="仅对已结束写入的数据启用；NFS 外部写入不受应用锁控制。"><Switch /></Form.Item>
          {cleanup ? <>
            <Alert type="warning" showIcon message="回收前重新校验归档副本和源内容，按保留期限处理；归档历史版本保留。请先停止对来源数据的写入。" className="section-alert" />
            <Form.Item name="retention_days" label="来源保留天数" rules={[{ required: true }]}><InputNumber min={1} precision={0} /></Form.Item>
          </> : null}
        </Form>
      </Modal>
      <Drawer rootClassName="admin-drawer" title={`${selected?.name || ''} · 归集记录`} open={Boolean(selected)} onClose={() => setSelected(null)} width="min(1100px, 95vw)">
        {selected ? (
          <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => void history(selected)} style={{ marginBottom: 16 }}>
            刷新记录
          </Button>
        ) : null}
        <Table<ExchangeRun>
          rowKey="id"
          dataSource={runs}
          size="small"
          loading={historyLoading}
          locale={{ emptyText: <EmptyBlock description="暂无归集记录" /> }}
          columns={stackColumns<ExchangeRun>([
            { title: '执行时间', dataIndex: 'created_at', render: formatDate },
            { title: '结果', dataIndex: 'status', render: statusTag },
            { title: '已校验 / 总数', render: (_, entry) => `${entry.verified_items} / ${entry.total_items}` },
            { title: '操作', render: (_, entry) => <Space><Button size="small" onClick={() => void details(entry.id)}>校验清单</Button>{['failed', 'partial'].includes(entry.status) ? <Button size="small" onClick={() => void retry(entry.id)}>重试</Button> : null}</Space> },
          ], compact)}
        />
        {selectedRun ? (
          <>
            <Typography.Title level={4}>执行 {selectedRun} 的文件回执</Typography.Title>
            <Table<ExchangeItem>
              rowKey="id"
              dataSource={items}
              size="small"
              scroll={compact ? undefined : { x: 800 }}
              locale={{ emptyText: <EmptyBlock description="本次执行没有文件回执" /> }}
              columns={stackColumns<ExchangeItem>([
                { title: '源文件', dataIndex: 'source_path', ellipsis: true, width: 230 },
                { title: '归档文件', dataIndex: 'target_path', ellipsis: true, width: 250 },
                { title: '大小', dataIndex: 'size', render: formatBytes, width: 100 },
                { title: '校验', dataIndex: 'verified', render: (value) => <Tag color={value ? 'success' : 'default'}>{value ? '一致' : '未完成'}</Tag>, width: 90 },
                { title: 'SHA-256', dataIndex: 'sha256', ellipsis: true, width: 200, render: (value) => <Typography.Text copyable={Boolean(value)}>{value || '—'}</Typography.Text> },
                { title: '失败原因', dataIndex: 'error', ellipsis: true, width: 200 },
              ], compact)}
            />
          </>
        ) : null}
      </Drawer>
    </div>
  );
}
