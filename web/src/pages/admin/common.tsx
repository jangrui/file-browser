import { useEffect, useMemo, useState } from 'react';
import type { ReactNode } from 'react';
import {
  App as AntApp,
  Alert,
  Button,
  Form,
  Grid,
  Input,
  InputNumber,
  Modal,
  Pagination,
  Select,
  Space,
  Spin,
  Switch,
  Table,
  Tag,
  Tooltip,
} from 'antd';
import type { TableColumnsType } from 'antd';
import type { ColumnType } from 'antd/es/table';
import { api, expectList } from '../../api/client';
import { EmptyBlock, PageHeading } from '../../components/Common';
import { AppIcon } from '../../components/ui/AppIcon';
import { formatError, useFeedback } from '../../hooks/useFeedback';
import type { JsonRecord } from '../../types';
import { formatDate, jsonText, keyOf, safeText } from '../../utils';
import '../../styles/pages-admin.css';

type JsonFormValues = Record<string, any>;

export function useCompact(): boolean {
  return Grid.useBreakpoint().md === false;
}

// 窄屏不做横向滚动：所有列并成一列，首要列在上，其余按“标签 值”排在下方，操作按钮放最后。
export function stackColumns<T extends object>(
  columns: TableColumnsType<T>,
  compact: boolean,
  primary = 0,
): TableColumnsType<T> {
  if (!compact) return columns;
  const list = columns as ColumnType<T>[];
  const isAction = (column: ColumnType<T>) => !column.title || column.title === '操作';
  const content = (column: ColumnType<T>, row: T, index: number): ReactNode => {
    const value = typeof column.dataIndex === 'string' ? (row as JsonRecord)[column.dataIndex] : undefined;
    if (column.render) return column.render(value, row, index) as ReactNode;
    return value === null || value === undefined || value === '' ? '—' : String(value);
  };
  return [{
    key: '__stacked',
    title: list[primary].title,
    render: (_value: unknown, row: T, index: number) => (
      <div className="admin-stack">
        <div className="admin-stack-primary">{content(list[primary], row, index)}</div>
        <dl className="admin-stack-meta">
          {list.map((column, position) => position === primary || isAction(column) ? null : (
            <div key={position}>
              <dt>{column.title as ReactNode}</dt>
              <dd>{content(column, row, index)}</dd>
            </div>
          ))}
        </dl>
        {list.map((column, position) => isAction(column)
          ? <div className="admin-stack-actions" key={position}>{content(column, row, index)}</div>
          : null)}
      </div>
    ),
  }];
}

export interface AdminSectionIntroProps {
  eyebrow?: string;
  title: string;
  description: string;
  actions?: ReactNode;
}

export function AdminSectionIntro({ title, description, actions }: AdminSectionIntroProps) {
  return <PageHeading level="section" title={title} description={description} actions={actions} />;
}

export type FieldKind = 'text' | 'password' | 'number' | 'switch' | 'select' | 'textarea' | 'json' | 'number-list' | 'text-list';

export interface AdminField {
  key: string;
  label: string;
  kind?: FieldKind;
  required?: boolean;
  createOnly?: boolean;
  editOnly?: boolean;
  placeholder?: string;
  help?: string;
  initial?: unknown;
  options?: Array<{ label: string; value: string | number }>;
  min?: number;
  max?: number;
  precision?: number;
  wide?: boolean;
}

export interface AdminRowAction {
  key: string;
  label: string;
  icon?: ReactNode;
  danger?: boolean;
  confirm?: string;
  visible?: (row: JsonRecord) => boolean;
  run: (row: JsonRecord) => Promise<unknown>;
}

export interface AdminResourcePanelProps {
  resource: string;
  title: string;
  description: string;
  eyebrow?: string;
  fields: AdminField[];
  columns?: Array<{ key: string; label: string; width?: number; render?: (value: unknown, row: JsonRecord) => ReactNode }>;
  idKey?: string;
  canCreate?: boolean;
  canEdit?: boolean;
  canDelete?: boolean;
  actions?: AdminRowAction[];
  help?: ReactNode;
  extraToolbar?: ReactNode;
}

export function rowId(row: JsonRecord, idKey = 'id'): string {
  return String(row[idKey] ?? keyOf(row));
}

function cellValue(value: unknown): ReactNode {
  if (value === null || value === undefined || value === '') return '—';
  if (typeof value === 'boolean') return value ? <Tag color="green">是</Tag> : <Tag>否</Tag>;
  if (Array.isArray(value)) return value.length ? value.map(String).join('、') : '—';
  if (typeof value === 'object') return <code className="inline-json">{safeText(value)}</code>;
  if (typeof value === 'string' && /^\d{4}-\d{2}-\d{2}T/.test(value)) return formatDate(value);
  return safeText(value);
}

// 新建时的初始值与编辑回填一致：json/列表字段转成文本框可编辑的字符串
function initialValues(fields: AdminField[]): JsonRecord {
  const values: JsonRecord = {};
  for (const field of fields) {
    if (field.initial === undefined) continue;
    if (field.kind === 'json') values[field.key] = jsonText(field.initial);
    else if ((field.kind === 'text-list' || field.kind === 'number-list') && Array.isArray(field.initial)) {
      values[field.key] = field.initial.join(', ');
    } else values[field.key] = field.initial;
  }
  return values;
}

function valuesForRow(fields: AdminField[], row: JsonRecord): JsonRecord {
  const values: JsonRecord = {};
  for (const field of fields) {
    const value = row[field.key];
    if (field.kind === 'json') values[field.key] = jsonText(value);
    else if (field.kind === 'number-list') {
      values[field.key] = Array.isArray(value) ? value.join(', ') : value ?? '';
    } else if (field.kind === 'text-list') {
      values[field.key] = Array.isArray(value) ? value.join(', ') : value ?? '';
    } else {
      values[field.key] = value ?? field.initial;
    }
  }
  return values;
}

function serializeValues(fields: AdminField[], values: JsonRecord, editing: boolean): JsonRecord {
  const payload: JsonRecord = {};
  for (const field of fields) {
    if (editing && field.createOnly) continue;
    const value = values[field.key];
    if (field.kind === 'json') {
      if (value === undefined || value === null || String(value).trim() === '') continue;
      try {
        payload[field.key] = JSON.parse(String(value));
      } catch {
        throw new Error(`${field.label} 必须是合法 JSON`);
      }
      continue;
    }
    if (field.kind === 'number-list') {
      payload[field.key] = String(value || '')
        .split(/[,，;\s]+/)
        .map((item) => Number(item.trim()))
        .filter((item) => Number.isFinite(item) && item > 0);
      continue;
    }
    if (field.kind === 'text-list') {
      payload[field.key] = String(value || '')
        .split(/[,，;\s]+/)
        .map((item) => item.trim())
        .filter(Boolean);
      continue;
    }
    if (field.kind === 'switch') {
      payload[field.key] = Boolean(value);
      continue;
    }
    if (value === undefined || value === null || value === '') {
      continue;
    }
    payload[field.key] = value;
  }
  return payload;
}

// Form.Item 会向子组件注入 value/checked/onChange 等属性，必须透传给实际控件
function FieldControl({ field, ...rest }: { field: AdminField; [key: string]: unknown }) {
  const kind = field.kind || 'text';
  if (kind === 'switch') return <Switch {...rest} />;
  if (kind === 'password') return <Input.Password {...rest} placeholder={field.placeholder} autoComplete="new-password" />;
  if (kind === 'number') {
    return (
      <InputNumber
        {...rest}
        min={field.min}
        max={field.max}
        precision={field.precision}
        placeholder={field.placeholder}
        style={{ width: '100%' }}
      />
    );
  }
  if (kind === 'select') {
    return <Select {...rest} options={field.options || []} placeholder={field.placeholder} showSearch optionFilterProp="label" />;
  }
  if (kind === 'textarea' || kind === 'text-list') return <Input.TextArea {...rest} rows={3} placeholder={field.placeholder} />;
  if (kind === 'json') return <Input.TextArea {...rest} rows={6} className="mono" placeholder={field.placeholder} />;
  return <Input {...rest} placeholder={field.placeholder} />;
}

export function AdminResourcePanel({
  resource,
  title,
  description,
  fields,
  columns,
  idKey = 'id',
  canCreate = true,
  canEdit = true,
  canDelete = true,
  actions = [],
  help,
  extraToolbar,
}: AdminResourcePanelProps) {
  const feedback = useFeedback();
  const { modal } = AntApp.useApp();
  const [form] = Form.useForm<JsonFormValues>();
  const [rows, setRows] = useState<JsonRecord[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [query, setQuery] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);
  const [editorOpen, setEditorOpen] = useState(false);
  const [editing, setEditing] = useState<JsonRecord | null>(null);
  const [saving, setSaving] = useState(false);
  const [actionLoading, setActionLoading] = useState<string | null>(null);
  const compact = useCompact();

  useEffect(() => {
    let active = true;
    async function load() {
      setLoading(true);
      try {
        const result = await api.adminList<JsonRecord>(resource, {
          q: query.trim() || undefined,
          page,
          page_size: pageSize,
        });
        const list = expectList<JsonRecord>(result, `/admin/${resource}`);
        if (!active) return;
        setRows(list.items);
        setTotal(list.total);
        setError(null);
      } catch (reason) {
        if (active) setError(formatError(reason));
      } finally {
        if (active) setLoading(false);
      }
    }
    void load();
    return () => {
      active = false;
    };
  }, [page, pageSize, query, refreshTick, resource]);

  function refresh() {
    setRefreshTick((value) => value + 1);
  }

  function openCreate() {
    setEditing(null);
    form.resetFields();
    form.setFieldsValue(initialValues(fields));
    setEditorOpen(true);
  }

  function openEdit(row: JsonRecord) {
    setEditing(row);
    form.resetFields();
    form.setFieldsValue(valuesForRow(fields, row));
    setEditorOpen(true);
  }

  async function save() {
    let values: JsonFormValues;
    try {
      values = await form.validateFields();
    } catch {
      return;
    }
    let payload: JsonRecord;
    try {
      payload = serializeValues(fields, values as JsonRecord, Boolean(editing));
    } catch (reason) {
      feedback.error(reason, '字段格式错误');
      return;
    }
    setSaving(true);
    try {
      if (editing) {
        await api.adminUpdate(resource, rowId(editing, idKey), payload);
        feedback.success(`${title}已更新`);
      } else {
        await api.adminCreate(resource, payload);
        feedback.success(`${title}已创建`);
      }
      setEditorOpen(false);
      refresh();
    } catch (reason) {
      feedback.error(reason, editing ? `更新${title}失败` : `创建${title}失败`);
    } finally {
      setSaving(false);
    }
  }

  function remove(row: JsonRecord) {
    modal.confirm({
      title: `删除${title}“${row.name || row.username || row.key || rowId(row, idKey)}”？`,
      content: '该操作会直接调用后端管理接口；依赖关系和审计结果以服务端校验为准。',
      okText: '删除',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.adminDelete(resource, rowId(row, idKey));
          feedback.success(`${title}已删除`);
          refresh();
        } catch (reason) {
          feedback.error(reason, `删除${title}失败`);
          throw reason;
        }
      },
    });
  }

  async function runAction(action: AdminRowAction, row: JsonRecord) {
    const run = async () => {
      const key = `${action.key}:${rowId(row, idKey)}`;
      setActionLoading(key);
      try {
        await action.run(row);
        feedback.success(`${action.label}已提交`);
        refresh();
      } catch (reason) {
        feedback.error(reason, `${action.label}失败`);
        throw reason;
      } finally {
        setActionLoading(null);
      }
    };
    if (action.confirm) {
      modal.confirm({
        title: action.label,
        content: action.confirm,
        okText: '确认',
        cancelText: '取消',
        okButtonProps: { danger: action.danger },
        onOk: run,
      });
    } else {
      await run().catch(() => undefined);
    }
  }

  const tableColumns = useMemo<TableColumnsType<JsonRecord>>(() => {
    const configured: Array<{
      key: string;
      label: string;
      width?: number;
      render?: (value: unknown, row: JsonRecord) => ReactNode;
    }> = columns || fields
      .filter((field) => !field.editOnly && field.kind !== 'password')
      .slice(0, 7)
      .map((field) => ({
        key: field.key,
        label: field.label,
        width: field.wide ? 280 : undefined,
        render: undefined,
      }));
    const result: TableColumnsType<JsonRecord> = [
      {
        title: 'ID',
        dataIndex: idKey,
        width: 78,
        render: (value: unknown) => <span className="mono muted">{safeText(value)}</span>,
      },
      ...configured.map((column) => ({
        title: column.label,
        dataIndex: column.key,
        key: column.key,
        width: column.width,
        ellipsis: true,
        render: column.render || ((value: unknown) => cellValue(value)),
      })),
      {
        title: '',
        key: '__actions',
        width: 44 * ((canEdit ? 1 : 0) + (canDelete ? 1 : 0) + actions.filter((action) => !action.visible || action.visible as (row: JsonRecord) => boolean).length) + 16,
        align: 'right',
        fixed: 'right',
        render: (_value, row) => (
          <Space size={0}>
            {actions.filter((action) => !action.visible || action.visible(row)).map((action) => (
              <Tooltip key={action.key} title={action.label}>
                <Button
                  type="text"
                  size="small"
                  danger={action.danger}
                  icon={action.icon}
                  loading={actionLoading === `${action.key}:${rowId(row, idKey)}`}
                  aria-label={action.label}
                  onClick={() => void runAction(action, row)}
                />
              </Tooltip>
            ))}
            {canEdit ? (
              <Tooltip title="编辑">
                <Button type="text" size="small" icon={<AppIcon name="edit" size="sm" />} aria-label="编辑" onClick={() => openEdit(row)} />
              </Tooltip>
            ) : null}
            {canDelete ? (
              <Tooltip title="删除">
                <Button type="text" size="small" danger icon={<AppIcon name="trash" size="sm" />} aria-label="删除" onClick={() => remove(row)} />
              </Tooltip>
            ) : null}
          </Space>
        ),
      },
    ];
    return result;
  }, [actions, canDelete, canEdit, columns, fields, idKey]);

  return (
    <div>
      <AdminSectionIntro
        title={title}
        description={description}
        actions={(
          <Space wrap>
            {extraToolbar}
            <Button icon={<AppIcon name="refresh" size="sm" />} onClick={refresh}>刷新</Button>
            {canCreate ? <Button type="primary" icon={<AppIcon name="plus" size="sm" />} onClick={openCreate}>新建</Button> : null}
          </Space>
        )}
      />
      {help ? <Alert className="admin-help" type="info" showIcon message={help} /> : null}
      {error ? (
        <Alert
          className="section-alert"
          type="error"
          showIcon
          message={`${title}接口不可用`}
          description={error}
          action={<Button size="small" onClick={refresh}>重试</Button>}
        />
      ) : null}
      <div className="table-toolbar">
        <Input.Search
          allowClear
          prefix={<AppIcon name="search" size="sm" />}
          placeholder="按名称或关键字查询"
          onSearch={(value) => {
            setQuery(value.trim());
            setPage(1);
          }}
        />
        <span className="table-toolbar-note">共 {total} 项</span>
      </div>
      <Table<JsonRecord>
        rowKey={(row) => rowId(row, idKey)}
        loading={loading}
        columns={stackColumns(tableColumns, compact, 1)}
        dataSource={rows}
        locale={{ emptyText: <EmptyBlock description={error ? '加载失败，请重试' : query ? '没有匹配的记录' : `暂无${title}记录`} /> }}
        pagination={false}
        scroll={compact ? undefined : { x: Math.max(720, tableColumns.length * 150) }}
      />
      <Pagination
        className="admin-pagination"
        current={page}
        pageSize={pageSize}
        total={total}
        showSizeChanger
        onChange={(nextPage, nextSize) => {
          setPage(nextSize !== pageSize ? 1 : nextPage);
          setPageSize(nextSize);
        }}
      />

      <Modal
        rootClassName="admin-modal"
        open={editorOpen}
        title={editing ? `编辑${title}` : `新建${title}`}
        okText={editing ? '保存' : '创建'}
        cancelText="取消"
        width={780}
        confirmLoading={saving}
        onOk={() => void save()}
        onCancel={() => setEditorOpen(false)}
      >
        <Form<JsonRecord> form={form} layout="vertical" requiredMark={false}>
          <div className="admin-form-grid">
            {fields
              .filter((field) => !(Boolean(editing) && field.createOnly))
              .map((field) => (
                <Form.Item
                  key={field.key}
                  className={field.wide || field.kind === 'json' || field.kind === 'textarea' ? 'wide-field' : undefined}
                  label={field.label}
                  name={field.key}
                  extra={field.help}
                  valuePropName={field.kind === 'switch' ? 'checked' : 'value'}
                  rules={[{ required: field.required && !(Boolean(editing) && field.createOnly), message: `请填写${field.label}` }]}
                >
                  <FieldControl field={field} />
                </Form.Item>
              ))}
          </div>
        </Form>
      </Modal>
    </div>
  );
}

export function JsonResourcePanel({
  resource,
  title,
  description,
  idKey = 'id',
  canCreate = true,
  canEdit = true,
  canDelete = true,
  help,
}: {
  resource: string;
  title: string;
  description: string;
  eyebrow?: string;
  idKey?: string;
  canCreate?: boolean;
  canEdit?: boolean;
  canDelete?: boolean;
  help?: ReactNode;
}) {
  const feedback = useFeedback();
  const { modal } = AntApp.useApp();
  const [rows, setRows] = useState<JsonRecord[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [query, setQuery] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);
  const [editorOpen, setEditorOpen] = useState(false);
  const [editing, setEditing] = useState<JsonRecord | null>(null);
  const [draft, setDraft] = useState('{}');
  const [draftError, setDraftError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const compact = useCompact();

  useEffect(() => {
    let active = true;
    async function load() {
      setLoading(true);
      try {
        const result = await api.adminList<JsonRecord>(resource, {
          q: query.trim() || undefined,
          page,
          page_size: pageSize,
        });
        const list = expectList<JsonRecord>(result, `/admin/${resource}`);
        if (!active) return;
        setRows(list.items);
        setTotal(list.total);
        setError(null);
      } catch (reason) {
        if (active) setError(formatError(reason));
      } finally {
        if (active) setLoading(false);
      }
    }
    void load();
    return () => {
      active = false;
    };
  }, [page, pageSize, query, refreshTick, resource]);

  function openCreate() {
    setEditing(null);
    setDraft('{}');
    setDraftError(null);
    setEditorOpen(true);
  }

  function openEdit(row: JsonRecord) {
    setEditing(row);
    setDraft(jsonText(row));
    setDraftError(null);
    setEditorOpen(true);
  }

  async function save() {
    let payload: unknown;
    try {
      payload = JSON.parse(draft);
      if (!payload || typeof payload !== 'object' || Array.isArray(payload)) throw new Error('管理资源必须是 JSON 对象');
    } catch (reason) {
      setDraftError(formatError(reason));
      return;
    }
    setSaving(true);
    try {
      if (editing) {
        await api.adminUpdate(resource, rowId(editing, idKey), payload as JsonRecord);
        feedback.success(`${title}已更新`);
      } else {
        await api.adminCreate(resource, payload as JsonRecord);
        feedback.success(`${title}已创建`);
      }
      setEditorOpen(false);
      setRefreshTick((value) => value + 1);
    } catch (reason) {
      setDraftError(formatError(reason));
    } finally {
      setSaving(false);
    }
  }

  function remove(row: JsonRecord) {
    modal.confirm({
      title: `删除${title}“${row.name || row.username || rowId(row, idKey)}”？`,
      content: '该操作由后端校验依赖关系并记录审计。',
      okText: '删除',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.adminDelete(resource, rowId(row, idKey));
          feedback.success(`${title}已删除`);
          setRefreshTick((value) => value + 1);
        } catch (reason) {
          feedback.error(reason, `删除${title}失败`);
          throw reason;
        }
      },
    });
  }

  const columns: TableColumnsType<JsonRecord> = [
    {
      title: 'ID',
      dataIndex: idKey,
      width: 90,
      render: (value: unknown) => <span className="mono">{safeText(value)}</span>,
    },
    {
      title: '名称',
      key: 'name',
      render: (_value, row) => safeText(row.name || row.provider || row.title || row.username || row.id),
    },
    {
      title: '状态',
      key: 'status',
      width: 130,
      render: (_value, row) => cellValue(row.enabled ?? row.status ?? row.active),
    },
    {
      title: '配置摘要',
      key: 'configuration',
      render: (_value, row) => <code className="inline-json">{JSON.stringify(row).slice(0, 180)}</code>,
    },
    {
      title: '更新时间',
      key: 'updated_at',
      width: 170,
      render: (_value, row) => formatDate(String(row.updated_at || row.created_at || '')),
    },
    {
      title: '',
      width: 100,
      fixed: 'right',
      align: 'right',
      render: (_value, row) => (
        <Space size={0}>
          {canEdit ? <Tooltip title="编辑 JSON"><Button type="text" icon={<AppIcon name="edit" size="sm" />} aria-label="编辑" onClick={() => openEdit(row)} /></Tooltip> : null}
          {canDelete ? <Tooltip title="删除"><Button danger type="text" icon={<AppIcon name="trash" size="sm" />} aria-label="删除" onClick={() => remove(row)} /></Tooltip> : null}
        </Space>
      ),
    },
  ];

  return (
    <div>
      <AdminSectionIntro
        title={title}
        description={description}
        actions={(
          <Space>
            <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => setRefreshTick((value) => value + 1)}>刷新</Button>
            {canCreate ? <Button type="primary" icon={<AppIcon name="plus" size="sm" />} onClick={openCreate}>新建</Button> : null}
          </Space>
        )}
      />
      {help ? <Alert className="admin-help" type="info" showIcon message={help} /> : null}
      {error ? (
        <Alert
          className="section-alert"
          type="error"
          showIcon
          message={`${title}接口不可用`}
          description={error}
          action={<Button size="small" onClick={() => setRefreshTick((value) => value + 1)}>重试</Button>}
        />
      ) : null}
      <div className="table-toolbar">
        <Input.Search
          allowClear
          prefix={<AppIcon name="search" size="sm" />}
          placeholder="按关键字查询"
          onSearch={(value) => {
            setQuery(value.trim());
            setPage(1);
          }}
        />
      </div>
      <Table<JsonRecord>
        rowKey={(row) => rowId(row, idKey)}
        loading={loading}
        columns={stackColumns(columns, compact, 1)}
        dataSource={rows}
        locale={{ emptyText: <EmptyBlock description={error ? '加载失败，请重试' : query ? '没有匹配的记录' : `暂无${title}记录`} /> }}
        pagination={false}
        scroll={compact ? undefined : { x: 920 }}
      />
      <Pagination
        className="admin-pagination"
        current={page}
        pageSize={pageSize}
        total={total}
        showSizeChanger
        onChange={(nextPage, nextSize) => {
          setPage(nextSize !== pageSize ? 1 : nextPage);
          setPageSize(nextSize);
        }}
      />

      <Modal
        rootClassName="admin-modal"
        open={editorOpen}
        title={editing ? `编辑${title} JSON` : `新建${title} JSON`}
        okText={editing ? '保存' : '创建'}
        cancelText="取消"
        width={760}
        confirmLoading={saving}
        onOk={() => void save()}
        onCancel={() => setEditorOpen(false)}
      >
        <Alert
          type="warning"
          showIcon
          message="按模块原始字段提交"
          description="下方 JSON 会原样发送到管理 API。秘密字段可能被后端脱敏；如返回 ****** 等占位值，请先查阅模块字段说明后再覆盖。"
        />
        <Input.TextArea
          className="admin-json-editor mono"
          value={draft}
          onChange={(event) => {
            setDraft(event.target.value);
            setDraftError(null);
          }}
          rows={18}
          status={draftError ? 'error' : undefined}
        />
        {draftError ? <Alert className="dialog-error" type="error" showIcon message={draftError} /> : null}
      </Modal>
    </div>
  );
}

export function ReadOnlyResourcePanel({
  resource,
  title,
  description,
  canDelete = false,
  canEdit = false,
}: {
  resource: string;
  title: string;
  description: string;
  eyebrow?: string;
  canDelete?: boolean;
  canEdit?: boolean;
}) {
  return (
    <AdminResourcePanel
      resource={resource}
      title={title}
      description={description}
      fields={[
        { key: 'name', label: '名称' },
        { key: 'status', label: '状态' },
        { key: 'created_at', label: '创建时间' },
      ]}
      canCreate={false}
      canEdit={canEdit}
      canDelete={canDelete}
    />
  );
}

export function SingletonJsonPanel({
  endpoint,
  title,
  description,
  method = 'PUT',
}: {
  endpoint: string;
  title: string;
  description: string;
  eyebrow?: string;
  method?: string;
}) {
  const feedback = useFeedback();
  const [raw, setRaw] = useState('{}');
  // 读到过真实配置才允许保存，否则占位的 {} 会覆盖后端配置。
  const [loaded, setLoaded] = useState(false);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);

  useEffect(() => {
    let active = true;
    setLoading(true);
    api.raw<unknown>(endpoint)
      .then((value) => {
        if (active) {
          setRaw(jsonText(value));
          setLoaded(true);
          setError(null);
        }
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
  }, [endpoint, refreshTick]);

  async function save() {
    let body: JsonRecord;
    try {
      const parsed = JSON.parse(raw) as unknown;
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw new Error('配置必须是 JSON 对象');
      body = parsed as JsonRecord;
    } catch (reason) {
      setError(formatError(reason));
      return;
    }
    setSaving(true);
    try {
      await api.raw(endpoint, { method, body });
      feedback.success(`${title}已保存`);
      setRefreshTick((value) => value + 1);
    } catch (reason) {
      setError(formatError(reason));
    } finally {
      setSaving(false);
    }
  }

  return (
    <div>
      <AdminSectionIntro
        title={title}
        description={description}
        actions={<Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => setRefreshTick((value) => value + 1)}>重新读取</Button>}
      />
      {error ? (
        <Alert
          className="section-alert"
          type="error"
          showIcon
          message={error}
          action={<Button size="small" onClick={() => setRefreshTick((value) => value + 1)}>重新读取</Button>}
        />
      ) : null}
      <Spin spinning={loading} tip="读取中">
        <Input.TextArea
          className="admin-json-editor mono"
          value={raw}
          onChange={(event) => setRaw(event.target.value)}
          rows={18}
          disabled={loading || !loaded}
        />
      </Spin>
      <div className="admin-form-footer">
        <Button type="primary" loading={saving} disabled={loading || !loaded} onClick={() => void save()}>保存配置</Button>
      </div>
    </div>
  );
}
