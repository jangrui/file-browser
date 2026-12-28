import { useMemo, useState } from 'react';
import type { Key } from 'react';
import { App as AntApp, Alert, Button, Grid, Input, Modal, Space, Table, Tag, Tooltip } from 'antd';
import type { TableColumnsType } from 'antd';
import { api, expectList } from '../api/client';
import { EmptyBlock, PageHeading } from '../components/Common';
import FileIcon from '../components/FileIcon';
import { AppIcon } from '../components/ui/AppIcon';
import { useAsyncResource } from '../hooks/useAsyncResource';
import { useFeedback } from '../hooks/useFeedback';
import type { FileInfo } from '../types';
import { formatBytes, formatDate, normalizePath } from '../utils';
import '../styles/pages-lists.css';

interface TrashEntry {
  id: string;
  owner_username?: string;
  path: string;
  name: string;
  is_dir: boolean;
  size: number;
  deleted_at: string;
}

function toFileInfo(entry: TrashEntry): FileInfo {
  return {
    name: entry.name,
    path: normalizePath(entry.path),
    size: Number(entry.size || 0),
    is_dir: Boolean(entry.is_dir),
    mod_time: entry.deleted_at,
  };
}

export default function TrashPage() {
  const feedback = useFeedback();
  const { modal } = AntApp.useApp();
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [query, setQuery] = useState('');
  const [selected, setSelected] = useState<Key[]>([]);
  const [restoreOpen, setRestoreOpen] = useState(false);
  const [restoreDest, setRestoreDest] = useState('');
  const [restoring, setRestoring] = useState(false);
  // 窄屏不做横向滚动：次要列并入首列下方。
  const compact = Grid.useBreakpoint().md === false;

  const { data, loading, error, reload } = useAsyncResource(
    async () => {
      const result = await api.trash({
        q: query.trim() || undefined,
        page,
        page_size: pageSize,
      });
      return expectList<TrashEntry>(result, '/trash');
    },
    {
      initialData: { items: [] as TrashEntry[], total: 0 },
      deps: [page, pageSize, query],
    },
  );

  const entries = data.items;
  const total = data.total;

  const selectedEntries = useMemo(
    () => entries.filter((entry) => selected.includes(entry.id)),
    [entries, selected],
  );

  async function restoreSelected() {
    if (!selected.length) return;
    setRestoring(true);
    try {
      const destination = restoreDest.trim() ? normalizePath(restoreDest) : undefined;
      await api.restoreTrash(selected.map(String), destination);
      feedback.success(`已提交恢复 ${selected.length} 项`);
      setSelected([]);
      setRestoreOpen(false);
      await reload();
    } catch (reason) {
      feedback.error(reason, '恢复失败');
    } finally {
      setRestoring(false);
    }
  }

  async function permanentlyDelete(ids: string[]) {
    if (!ids.length) return;
    try {
      await api.deleteTrash(ids);
      feedback.success(`已永久删除 ${ids.length} 项`);
      setSelected((current) => current.filter((id) => !ids.includes(String(id))));
      await reload();
    } catch (reason) {
      feedback.error(reason, '永久删除失败');
      throw reason;
    }
  }

  function confirmPermanentDelete(ids: string[]) {
    modal.confirm({
      title: `永久删除 ${ids.length} 个项目？`,
      content: '永久删除后无法恢复。',
      okText: '永久删除',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: () => permanentlyDelete(ids),
    });
  }

  function clearTrash() {
    modal.confirm({
      title: '清空回收站？',
      content: '所有当前账号可管理的回收站项目都将被永久删除，且无法撤销。',
      okText: '清空回收站',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.clearTrash();
          feedback.success('回收站已清空');
          setSelected([]);
          await reload();
        } catch (reason) {
          feedback.error(reason, '清空回收站失败');
          throw reason;
        }
      },
    });
  }

  const rowActions = (entry: TrashEntry) => (
    <Space size={2}>
      <Tooltip title="恢复">
        <Button
          type="text"
          icon={<AppIcon name="restore" size="sm" />}
          aria-label={`恢复 ${entry.name}`}
          onClick={() => {
            setSelected([entry.id]);
            setRestoreDest('');
            setRestoreOpen(true);
          }}
        />
      </Tooltip>
      <Tooltip title="永久删除">
        <Button
          type="text"
          danger
          icon={<AppIcon name="trash" size="sm" />}
          aria-label={`永久删除 ${entry.name}`}
          onClick={() => confirmPermanentDelete([entry.id])}
        />
      </Tooltip>
    </Space>
  );

  const columns: TableColumnsType<TrashEntry> = [
    {
      title: '回收项目',
      dataIndex: 'name',
      render: (_value, entry) => (
        <div className="entity-cell">
          <span className="entity-icon"><FileIcon file={toFileInfo(entry)} size={20} /></span>
          <div>
            <strong>{entry.name}</strong>
            <small title={entry.path}>{entry.path}</small>
            {compact ? (
              <>
                <div className="list-row-meta">
                  {entry.is_dir ? '文件夹' : '文件'} · {formatBytes(Number(entry.size || 0))} · {entry.owner_username || '—'}
                </div>
                <div className="list-row-meta">删除于 {formatDate(entry.deleted_at)}</div>
                <div className="list-row-actions">{rowActions(entry)}</div>
              </>
            ) : null}
          </div>
        </div>
      ),
    },
    {
      title: '类型',
      dataIndex: 'is_dir',
      width: 100,
      render: (isDir: boolean) => (isDir ? <Tag>文件夹</Tag> : <Tag bordered={false}>文件</Tag>),
    },
    {
      title: '大小',
      dataIndex: 'size',
      width: 120,
      render: (value: number) => formatBytes(Number(value || 0)),
    },
    {
      title: '所有者',
      dataIndex: 'owner_username',
      width: 140,
      ellipsis: true,
      render: (value?: string) => value || '—',
    },
    {
      title: '删除时间',
      dataIndex: 'deleted_at',
      width: 180,
      render: (value: string) => formatDate(value),
    },
    {
      title: '',
      key: 'actions',
      width: 170,
      align: 'right',
      render: (_value, entry) => rowActions(entry),
    },
  ];

  return (
    <div className="page-body fb-page-enter lists-page">
      <PageHeading
        title="回收站"
        description="能否恢复取决于原挂载、权限和同名冲突。"
        actions={(
          <Space wrap>
            <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => void reload()}>刷新</Button>
            <Button
              danger
              icon={<AppIcon name="trash" size="sm" />}
              disabled={!total}
              onClick={clearTrash}
            >
              清空回收站
            </Button>
          </Space>
        )}
      />

      <section className="content-card trash-card">
        <div className="table-toolbar">
          <Input.Search
            allowClear
            prefix={<AppIcon name="search" size="sm" />}
            placeholder="搜索名称或原路径"
            onSearch={(value) => {
              setQuery(value.trim());
              setPage(1);
              setSelected([]);
            }}
          />
          {selected.length ? (
            <Space wrap>
              <span className="selection-count">已选择 {selected.length} 项</span>
              <Button
                icon={<AppIcon name="restore" size="sm" />}
                onClick={() => {
                  setRestoreDest('');
                  setRestoreOpen(true);
                }}
              >
                恢复
              </Button>
              <Button danger icon={<AppIcon name="trash" size="sm" />} onClick={() => confirmPermanentDelete(selected.map(String))}>
                永久删除
              </Button>
            </Space>
          ) : null}
        </div>

        {error ? (
          <Alert
            className="section-alert"
            type="error"
            showIcon
            message="暂时无法加载回收站"
            description={error}
            action={<Button size="small" onClick={() => void reload()}>重试</Button>}
          />
        ) : null}

        <Table<TrashEntry>
          rowKey="id"
          loading={loading}
          columns={compact ? columns.slice(0, 1) : columns}
          dataSource={entries}
          locale={{ emptyText: <EmptyBlock description={loading ? '正在加载' : error ? '加载失败' : query ? '没有匹配的回收站项目' : '回收站为空'} /> }}
          rowSelection={{
            selectedRowKeys: selected,
            onChange: setSelected,
            columnWidth: compact ? 44 : undefined,
          }}
          pagination={{
            current: page,
            pageSize,
            total,
            showSizeChanger: true,
            pageSizeOptions: [20, 50, 100],
            showTotal: (count) => `共 ${count} 项`,
            onChange: (nextPage, nextSize) => {
              setPage(nextSize !== pageSize ? 1 : nextPage);
              setPageSize(nextSize);
              setSelected([]);
            },
          }}
          tableLayout={compact ? 'fixed' : undefined}
          scroll={compact ? undefined : { x: 820 }}
        />
      </section>

      <Modal
        open={restoreOpen}
        className="lists-modal"
        title={`恢复 ${selectedEntries.length || selected.length} 个项目`}
        okText="恢复"
        cancelText="取消"
        confirmLoading={restoring}
        onOk={() => void restoreSelected()}
        onCancel={() => setRestoreOpen(false)}
      >
        <p className="dialog-hint">
          默认恢复到项目删除前的位置。若原位置已失效或出现同名项目，可在这里填写新的完整虚拟路径。
        </p>
        <Input
          value={restoreDest}
          onChange={(event) => setRestoreDest(event.target.value)}
          placeholder="/home/username/restored"
          aria-label="恢复目标路径"
        />
        <div className="restore-preview">
          {selectedEntries.slice(0, 4).map((entry) => (
            <div key={entry.id}>
              <span>{entry.name}</span>
              <small>{entry.path}</small>
            </div>
          ))}
          {selectedEntries.length > 4 ? <small>另有 {selectedEntries.length - 4} 项</small> : null}
        </div>
      </Modal>
    </div>
  );
}
