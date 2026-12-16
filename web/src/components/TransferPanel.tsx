import { useEffect, useRef, useState } from 'react';
import { Alert, Badge, Button, Empty, Progress, Space, Tag, Tooltip, Typography } from 'antd';
import { Link } from 'react-router-dom';
import { api } from '../api/client';
import { formatError, useFeedback } from '../hooks/useFeedback';
import { useTransfers } from '../store/transfers';
import type { TaskRecord, TransferRecord } from '../types';
import { cancelUpload, forgetUpload, needsUploadFile, pauseUpload, reselectUpload, resumeUpload } from '../upload';
import { AppIcon } from './ui/AppIcon';

function taskStatus(status?: string): TransferRecord['status'] {
  const key = (status || '').toLowerCase();
  if (['success', 'succeeded', 'completed', 'done'].includes(key)) return 'success';
  if (['error', 'failed', 'failure'].includes(key)) return 'error';
  if (['cancelled', 'canceled', 'removed'].includes(key)) return 'cancelled';
  if (['paused', 'waiting'].includes(key)) return 'paused';
  if (['running', 'processing', 'active'].includes(key)) return 'running';
  return 'pending';
}

function toTransfer(task: TaskRecord, index: number): TransferRecord {
  const id = task.id ?? task.task_id ?? index;
  const total = Number(task.total || 0);
  const processed = Number(task.processed ?? task.progress ?? 0);
  const status = taskStatus(String(task.status || ''));
  const progress = total > 0
    ? Math.min(100, Math.round((processed / total) * 100))
    : status === 'success' ? 100 : 0;
  const type = String(task.type || task.action || '任务');
  const sources = Array.isArray(task.sources) ? task.sources.map(String) : [];
  const target = (task.result as { target_directory?: unknown } | undefined)?.target_directory;
  return {
    id: `task-${String(id)}`,
    taskId: String(id),
    label: `${type}${sources.length ? ` · ${sources.length} 项` : ''}`,
    kind: 'task',
    status,
    progress,
    size: total,
    uploaded: processed,
    targetDirectory: typeof target === 'string' ? target : undefined,
    message: task.error ? formatError(String(task.error)) : String(task.status || '等待任务更新'),
  };
}

const statusText: Record<TransferRecord['status'], string> = {
  pending: '等待',
  running: '进行中',
  paused: '已暂停',
  success: '已完成',
  error: '失败',
  cancelled: '已取消',
};

const statusColor: Record<TransferRecord['status'], string> = {
  pending: 'default',
  running: 'processing',
  paused: 'warning',
  success: 'success',
  error: 'error',
  cancelled: 'default',
};

export default function TransferPanel() {
  const feedback = useFeedback();
  const { items, open, minimized, refreshTasksTick, setOpen, setMinimized, clearFinished, replaceTasks } = useTransfers();
  const [taskError, setTaskError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const fileInputRef = useRef<HTMLInputElement>(null);
  const reselectId = useRef<string>();

  async function refreshTasks() {
    setLoading(true);
    try {
      const result = await api.tasks();
      if (!result || !Array.isArray(result.items) || typeof result.total !== 'number') {
        throw new Error('任务列表数据不完整，请稍后重试');
      }
      replaceTasks(result.items.map(toTransfer));
      setTaskError(null);
    } catch (reason) {
      setTaskError(formatError(reason));
    } finally {
      setLoading(false);
    }
  }

  useEffect(() => {
    if (refreshTasksTick > 0) void refreshTasks();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [refreshTasksTick]);

  useEffect(() => {
    void refreshTasks();
    const interval = window.setInterval(() => void refreshTasks(), 8000);
    let source: EventSource | null = null;
    try {
      source = new EventSource('/api/v1/tasks/stream', { withCredentials: true });
      source.onmessage = () => void refreshTasks();
      source.addEventListener('task', () => void refreshTasks());
      source.onerror = () => {
        source?.close();
        source = null;
      };
    } catch {
      source = null;
    }
    return () => {
      window.clearInterval(interval);
      source?.close();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const active = items.filter((item) => ['pending', 'running', 'paused'].includes(item.status));
  const completed = items.filter((item) => ['success', 'error', 'cancelled'].includes(item.status));

  async function cancelTask(item: TransferRecord) {
    if (!item.taskId) return;
    try {
      await api.cancelTask(item.taskId);
      useTransfers.getState().update(item.id, { status: 'cancelled', message: '取消请求已提交' });
      feedback.success('已请求取消任务');
      void refreshTasks();
    } catch (reason) {
      feedback.error(reason, '取消任务失败');
    }
  }

  if (!open) {
    return (
      <Tooltip title="传输与后台任务">
        <Button
          className="transfer-fab"
          type="primary"
          shape="round"
          icon={<AppIcon name="cloudUpload" size="md" />}
          onClick={() => setOpen(true)}
        >
          任务 {active.length ? <Badge count={active.length} size="small" /> : null}
        </Button>
      </Tooltip>
    );
  }

  return (
    <aside className={`transfer-panel${minimized ? ' is-minimized' : ''}`} aria-label="传输任务面板">
      <input ref={fileInputRef} hidden type="file" onChange={(event) => {
        const file = event.currentTarget.files?.[0];
        event.currentTarget.value = '';
        if (!file || !reselectId.current) return;
        try {
          reselectUpload(reselectId.current, file);
        } catch (reason) {
          feedback.error(reason, '无法继续上传');
        }
      }} />
      <div className="transfer-head">
        <div>
          <span className="transfer-kicker">TRANSFER QUEUE</span>
          <strong>文件处理</strong>
        </div>
        <Space size={2}>
          <Button
            type="text"
            size="small"
            icon={<AppIcon name="refresh" size="sm" spin={loading} />}
            aria-label="刷新任务"
            onClick={() => void refreshTasks()}
          />
          <Button
            type="text"
            size="small"
            icon={<AppIcon name={minimized ? 'expand' : 'minimize'} size="sm" />}
            aria-label={minimized ? '展开任务面板' : '最小化任务面板'}
            onClick={() => setMinimized(!minimized)}
          />
          <Button
            type="text"
            size="small"
            icon={<AppIcon name="close" size="sm" />}
            aria-label="关闭任务面板"
            onClick={() => setOpen(false)}
          />
        </Space>
      </div>
      {!minimized ? (
        <div className="transfer-body">
          {taskError ? (
            <Alert
              type="warning"
              showIcon
              className="transfer-alert"
              message="暂时无法加载后台任务"
              description={taskError}
            />
          ) : null}
          {!items.length ? (
            <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="暂无上传或后台任务" />
          ) : (
            <div className="transfer-list">
              {items.map((item) => (
                <article className="transfer-item" key={item.id}>
                  <div className="transfer-item-top">
                    <span className="transfer-kind-icon">
                      <AppIcon name={item.kind === 'upload' ? 'cloudUpload' : 'exchange'} size="sm" />
                    </span>
                    <div className="transfer-item-copy">
                      <strong title={item.label}>{item.label}</strong>
                      {item.targetPath ? <span title={item.targetPath}>{item.targetPath}</span> : null}
                      <Tooltip title={item.sha256 ? `SHA-256: ${item.sha256}` : undefined}>
                        <span>{item.message || statusText[item.status]}</span>
                      </Tooltip>
                    </div>
                    <Tag color={statusColor[item.status]}>{statusText[item.status]}</Tag>
                  </div>
                  <Progress
                    percent={item.progress}
                    size="small"
                    status={item.status === 'error' ? 'exception' : item.status === 'success' ? 'success' : 'active'}
                  />
                  <div className="transfer-actions">
                    {item.status === 'success' && item.targetDirectory ? (
                      <Link
                        to={`/files?${new URLSearchParams({ path: item.targetDirectory })}`}
                        onClick={() => setOpen(false)}
                      >
                        打开目标目录
                      </Link>
                    ) : null}
                    {item.kind === 'upload' && item.status === 'running' && item.stage !== 'publishing' ? (
                      <Button type="link" size="small" icon={<AppIcon name="pause" size="xs" />} onClick={() => pauseUpload(item.id)}>
                        暂停
                      </Button>
                    ) : null}
                    {needsUploadFile(item) ? (
                      <>
                        <Button type="link" size="small" onClick={() => {
                          reselectId.current = item.id;
                          fileInputRef.current?.click();
                        }}>重新选择原文件</Button>
                        <Button type="link" size="small" onClick={() => forgetUpload(item.id)}>移除记录</Button>
                      </>
                    ) : null}
                    {item.kind === 'upload' && !needsUploadFile(item) && ['paused', 'error'].includes(item.status) ? (
                      <Button type="link" size="small" icon={<AppIcon name="play" size="xs" />} onClick={() => resumeUpload(item.id)}>
                        继续
                      </Button>
                    ) : null}
                    {item.kind === 'upload' && !needsUploadFile(item) && item.stage !== 'publishing' && ['pending', 'running', 'paused', 'error'].includes(item.status) ? (
                      <Button type="link" size="small" danger icon={<AppIcon name="stop" size="xs" />} onClick={() => cancelUpload(item.id)}>
                        取消
                      </Button>
                    ) : null}
                    {item.kind === 'task' && ['pending', 'running', 'paused'].includes(item.status) ? (
                      <Button type="link" size="small" danger onClick={() => void cancelTask(item)}>
                        取消任务
                      </Button>
                    ) : null}
                  </div>
                </article>
              ))}
            </div>
          )}
        </div>
      ) : null}
      {!minimized ? (
        <div className="transfer-foot">
          <Typography.Text type="secondary">
            {active.length} 个进行中 · {completed.length} 个已结束
          </Typography.Text>
          <Button type="text" size="small" icon={<AppIcon name="clear" size="xs" />} onClick={() => {
            completed.filter((item) => item.kind === 'upload').forEach((item) => forgetUpload(item.id));
            clearFinished();
          }}>
            清除已结束
          </Button>
        </div>
      ) : null}
    </aside>
  );
}
