import { useMemo, useState } from 'react';
import { useDroppable } from '@dnd-kit/core';
import { Alert, Breadcrumb, Button, Dropdown, Grid, Input, Tooltip } from 'antd';
import type { MenuProps } from 'antd';
import { useMounts } from '../../store/mounts';
import type { HistoryEntry } from '../../types';
import { normalizePath, parentPath, pathParts } from '../../utils';
import { useWorkspaceDnd } from '../dnd/WorkspaceDndProvider';
import { validateFileDrop } from '../dnd/validation';
import { AppIcon } from '../ui/AppIcon';

function DroppableCrumb({
  path,
  label,
  readOnly,
  onNavigate,
}: {
  path: string;
  label: string;
  readOnly: boolean;
  onNavigate: (path: string) => void;
}) {
  const { activeDrag } = useWorkspaceDnd();
  const mounts = useMounts((state) => state.mounts);
  const { setNodeRef, isOver } = useDroppable({
    id: `crumb-drop:${path}`,
    data: {
      accept: 'file-move',
      destPath: path,
      readOnly,
      label,
    },
    disabled: activeDrag?.type !== 'file-move' || path === '/',
  });

  const validation = useMemo(() => {
    if (!isOver || activeDrag?.type !== 'file-move') return null;
    return validateFileDrop(activeDrag.sources, path, readOnly, mounts);
  }, [activeDrag, isOver, mounts, path, readOnly]);

  return (
    <button
      ref={setNodeRef}
      type="button"
      className={`crumb-button${validation ? (validation.valid ? ' is-drop-target' : ' is-drop-invalid') : ''}`}
      onClick={() => onNavigate(path)}
    >
      {label}
    </button>
  );
}

export function PathBar({
  currentPath,
  readOnly,
  recent,
  historyError,
  pathEditing,
  setPathEditing,
  onNavigate,
  onRefresh,
}: {
  currentPath: string;
  readOnly: boolean;
  recent: HistoryEntry[];
  historyError: string | null;
  pathEditing: boolean;
  setPathEditing: (editing: boolean) => void;
  onNavigate: (path: string) => void;
  onRefresh: () => void;
}) {
  const [pathDraft, setPathDraft] = useState(currentPath);
  const mounts = useMounts((state) => state.mounts);
  const compact = Grid.useBreakpoint().md === false;
  const startEditing = () => {
    setPathDraft(currentPath);
    setPathEditing(true);
  };

  const recentItems: MenuProps['items'] = historyError
    ? [{ key: 'history-error', label: historyError, disabled: true }]
    : recent.length
      ? recent.map((entry, index) => ({
        key: `history-${index}-${entry.path}`,
        label: entry.path,
        onClick: () => onNavigate(entry.path),
      }))
      : [{ key: 'history-empty', label: '当前空间暂无最近路径', disabled: true }];

  return (
    <section className="path-section">
      <div className="path-row">
        <div className="path-nav">
          <Tooltip title="返回上级目录">
            <Button
              type="text"
              icon={<AppIcon name="arrowUp" size="md" />}
              aria-label="返回上级目录"
              disabled={currentPath === '/'}
              onClick={() => onNavigate(parentPath(currentPath))}
            />
          </Tooltip>
          {pathEditing ? (
            <Input
              autoFocus
              className="path-input"
              prefix={<AppIcon name="folderOpen" size="sm" />}
              value={pathDraft}
              onChange={(event) => setPathDraft(event.target.value)}
              onPressEnter={() => onNavigate(pathDraft)}
              onKeyDown={(event) => {
                if (event.key === 'Escape') {
                  setPathDraft(currentPath);
                  setPathEditing(false);
                }
              }}
              aria-label="输入虚拟路径"
              suffix={<Button size="small" type="link" onClick={() => onNavigate(pathDraft)}>前往</Button>}
            />
          ) : (
            <Breadcrumb
              className="path-breadcrumb"
              items={pathParts(currentPath).map((part) => {
                const partNorm = normalizePath(part.path);
                const partMount = mounts.find((m) => partNorm === normalizePath(m.path) || partNorm.startsWith(`${normalizePath(m.path)}/`));
                const partReadOnly = partNorm === '/' || Boolean(partMount?.read_only);
                return {
                  title: (
                    <DroppableCrumb
                      path={part.path}
                      label={part.label}
                      readOnly={partReadOnly}
                      onNavigate={onNavigate}
                    />
                  ),
                };
              })}
            />
          )}
          {compact ? null : (
            <Tooltip title="编辑路径">
              <Button
                type="text"
                icon={<AppIcon name="edit" size="sm" />}
                aria-label="编辑路径"
                onClick={startEditing}
              />
            </Tooltip>
          )}
        </div>
        <div className="path-tools">
          {compact ? (
            <Dropdown
              trigger={['click']}
              menu={{ items: [
                { key: 'edit', label: '编辑路径', icon: <AppIcon name="edit" size="sm" />, onClick: startEditing },
                { key: 'refresh', label: '刷新当前目录', icon: <AppIcon name="refresh" size="sm" />, onClick: onRefresh },
                { key: 'recent', label: '最近路径', icon: <AppIcon name="history" size="sm" />, children: recentItems },
              ] }}
            >
              <Button type="text" icon={<AppIcon name="more" size="sm" />} aria-label="路径操作" />
            </Dropdown>
          ) : (
            <>
              <Dropdown menu={{ items: recentItems }} trigger={['click']}>
                <Button type="text" icon={<AppIcon name="history" size="sm" />}>最近路径</Button>
              </Dropdown>
              <Tooltip title="刷新当前目录">
                <Button
                  type="text"
                  icon={<AppIcon name="refresh" size="sm" />}
                  aria-label="刷新当前目录"
                  onClick={onRefresh}
                />
              </Tooltip>
            </>
          )}
        </div>
      </div>
      {readOnly ? (
        <Alert
          type="info"
          showIcon
          banner
          message="当前空间为只读"
          description="可以浏览、搜索、预览和下载；上传、重命名、移动与删除由服务端权限策略限制。"
        />
      ) : null}
      {historyError ? <div className="inline-meta-error">最近路径暂时不可用：{historyError}</div> : null}
    </section>
  );
}
