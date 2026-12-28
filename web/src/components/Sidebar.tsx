import { useEffect, useMemo, useRef, useState } from 'react';
import type { KeyboardEvent as ReactKeyboardEvent, PointerEvent as ReactPointerEvent } from 'react';
import { useDroppable } from '@dnd-kit/core';
import { SortableContext, arrayMove, useSortable, verticalListSortingStrategy } from '@dnd-kit/sortable';
import { CSS } from '@dnd-kit/utilities';
import { Button, Drawer, Dropdown, Spin, Tooltip, Tree, Typography } from 'antd';
import type { MenuProps } from 'antd';
import type { DataNode } from 'antd/es/tree';
import { NavLink, useLocation, useNavigate } from 'react-router-dom';
import { api } from '../api/client';
import { useFeedback } from '../hooks/useFeedback';
import { sortMountsByPreference, useMounts } from '../store/mounts';
import { SIDEBAR_DEFAULT_WIDTH, SIDEBAR_MAX_WIDTH, SIDEBAR_MIN_WIDTH, usePreferences } from '../store/preferences';
import { useSession } from '../store/session';
import type { FileInfo, MountView } from '../types';
import { mountKindLabel, normalizePath, pathMount } from '../utils';
import { useWorkspaceDnd } from './dnd/WorkspaceDndProvider';
import { validateFileDrop } from './dnd/validation';
import { AppIcon, type IconName } from './ui/AppIcon';
import { BrandMark } from './ui/BrandMark';

interface WorkspaceNode extends DataNode {
  path?: string;
  readOnly?: boolean;
}

const KIND_ORDER = ['home', 'group', 'public', 'dataset', 'share', 'custom'];
const KIND_ICON: Record<string, IconName> = {
  home: 'home',
  group: 'team',
  public: 'cloudServer',
  dataset: 'database',
  share: 'share',
  custom: 'folder',
};

function updateNode(nodes: WorkspaceNode[], key: React.Key, children: WorkspaceNode[], isLeaf = false): WorkspaceNode[] {
  return nodes.map((node) => {
    if (node.key === key) return { ...node, children: children.length ? children : undefined, isLeaf };
    if (node.children) return { ...node, children: updateNode(node.children as WorkspaceNode[], key, children, isLeaf) };
    return node;
  });
}

function hasNode(nodes: WorkspaceNode[], key: React.Key): boolean {
  return nodes.some((node) => node.key === key || (node.children ? hasNode(node.children as WorkspaceNode[], key) : false));
}

function DroppableTreeNodeLabel({
  path,
  label,
  readOnly,
}: {
  path: string;
  label: string;
  readOnly?: boolean;
}) {
  const { activeDrag } = useWorkspaceDnd();
  const mounts = useMounts((state) => state.mounts);
  const { setNodeRef, isOver } = useDroppable({
    id: `tree-drop:${path}`,
    data: {
      accept: 'file-move',
      destPath: path,
      readOnly,
      label,
    },
    disabled: activeDrag?.type !== 'file-move',
  });

  const validation = useMemo(() => {
    if (!isOver || activeDrag?.type !== 'file-move') return null;
    return validateFileDrop(activeDrag.sources, path, readOnly, mounts);
  }, [activeDrag, isOver, mounts, path, readOnly]);

  return (
    <span
      ref={setNodeRef}
      className={`tree-drop-node${validation ? (validation.valid ? ' is-drop-target' : ' is-drop-invalid') : ''}`}
      title={label}
    >
      <span>{label}</span>
    </span>
  );
}

function SortableMountRow({
  mount,
  kind,
  index,
  total,
  active,
  expanded,
  subtree,
  expandedTreeKeys,
  selectedTreeKeys,
  onSelect,
  onToggleExpand,
  onLoadTreeNode,
  onExpandTreeKeys,
  onClickTreeNode,
  onMoveByOffset,
  onResetOrder,
}: {
  mount: MountView;
  kind: string;
  index: number;
  total: number;
  active: boolean;
  expanded: boolean;
  subtree: WorkspaceNode[];
  expandedTreeKeys: React.Key[];
  selectedTreeKeys: React.Key[];
  onSelect: (path: string) => void;
  onToggleExpand: (path: string) => void;
  onLoadTreeNode: (node: WorkspaceNode) => Promise<void>;
  onExpandTreeKeys: (keys: React.Key[]) => void;
  onClickTreeNode: (node: WorkspaceNode) => void;
  onMoveByOffset: (kind: string, index: number, delta: number) => void;
  onResetOrder: () => void;
}) {
  const mountPath = normalizePath(mount.path);
  const label = mount.name || mount.key;
  const { activeDrag } = useWorkspaceDnd();
  const mounts = useMounts((state) => state.mounts);
  // 所有空间都在同一存储时，存储名无法区分任何东西，只会挤占空间名称。
  const showStorage = new Set(mounts.map((item) => item.storage_name).filter(Boolean)).size > 1;

  const {
    attributes,
    listeners,
    setNodeRef: setSortableRef,
    transform,
    transition,
    isDragging,
  } = useSortable({
    id: `mount-sort:${mountPath}`,
    data: {
      type: 'mount-sort',
      kind,
      mountPath,
      label,
    },
  });

  const { setNodeRef: setDropRef, isOver } = useDroppable({
    id: `mount-drop:${mountPath}`,
    data: {
      accept: 'file-move',
      destPath: mountPath,
      readOnly: Boolean(mount.read_only),
      label,
    },
    disabled: activeDrag?.type !== 'file-move',
  });

  const validation = useMemo(() => {
    if (!isOver || activeDrag?.type !== 'file-move') return null;
    return validateFileDrop(activeDrag.sources, mountPath, Boolean(mount.read_only), mounts);
  }, [activeDrag, isOver, mount.read_only, mountPath, mounts]);

  const setCombinedRef = (el: HTMLDivElement | null) => {
    setSortableRef(el);
    setDropRef(el);
  };

  const style = {
    // 各行高度不同（名称可能换行），只平移、不缩放。
    transform: CSS.Translate.toString(transform),
    transition,
  };

  const menuItems: MenuProps['items'] = [
    {
      key: 'up',
      label: '上移一位',
      icon: <AppIcon name="arrowUp" size="xs" />,
      disabled: index === 0,
      onClick: () => onMoveByOffset(kind, index, -1),
    },
    {
      key: 'down',
      label: '下移一位',
      icon: <AppIcon name="arrowDown" size="xs" />,
      disabled: index >= total - 1,
      onClick: () => onMoveByOffset(kind, index, 1),
    },
    { type: 'divider' },
    {
      key: 'reset',
      label: '恢复默认顺序',
      icon: <AppIcon name="refresh" size="xs" />,
      onClick: onResetOrder,
    },
  ];

  return (
    <div>
      <div
        ref={setCombinedRef}
        style={style}
        className={`mount-sort-row${active ? ' is-active' : ''}${isDragging ? ' is-dragging' : ''}${
          validation ? (validation.valid ? ' is-drop-target' : ' is-drop-invalid') : ''
        }`}
      >
        <button
          type="button"
          className={`mount-expand-btn${expanded ? ' is-expanded' : ''}`}
          aria-label={expanded ? `收起 ${label} 目录` : `展开 ${label} 目录`}
          aria-expanded={expanded}
          onClick={() => onToggleExpand(mountPath)}
        >
          <AppIcon name="right" size="xs" />
        </button>
        {total > 1 ? (
          <button
            type="button"
            className="mount-drag-handle"
            aria-label={`拖拽排序 ${label}`}
            title="拖动调整空间顺序（空格+方向键亦可）"
            {...attributes}
            {...listeners}
          >
            <AppIcon name="grip" size="xs" />
          </button>
        ) : null}
        <button
          type="button"
          className="mount-link-btn"
          title={mount.storage_name ? `${label} (${mount.storage_name})` : label}
          onClick={() => onSelect(mountPath)}
        >
          <AppIcon name={KIND_ICON[mount.kind] || 'folder'} size="sm" />
          <span className="tree-mount-title">
            <span>{label}</span>
            {showStorage && mount.storage_name ? <small>{mount.storage_name}</small> : null}
          </span>
        </button>
        {total > 1 ? (
          <Dropdown menu={{ items: menuItems }} trigger={['click']} placement="bottomRight">
            <Button
              type="text"
              size="small"
              className="mount-more-btn"
              icon={<AppIcon name="more" size="xs" />}
              aria-label={`调整 ${label} 顺序`}
            />
          </Dropdown>
        ) : null}
      </div>
      {expanded ? (
        <div className="mount-subtree">
          {subtree.length ? (
            <Tree
              className="workspace-tree"
              blockNode
              showIcon
              treeData={subtree}
              loadData={(node) => onLoadTreeNode(node as WorkspaceNode)}
              selectedKeys={selectedTreeKeys}
              expandedKeys={expandedTreeKeys}
              onExpand={onExpandTreeKeys}
              onClick={(_, node) => onClickTreeNode(node as unknown as WorkspaceNode)}
            />
          ) : (
            <div className="sidebar-empty" style={{ margin: '4px 8px', fontSize: 11 }}>暂无子目录</div>
          )}
        </div>
      ) : null}
    </div>
  );
}

interface SidebarContentProps {
  onNavigate?: () => void;
  collapsed?: boolean;
  onToggleCollapse?: () => void;
}

function SidebarContent({ onNavigate, collapsed = false, onToggleCollapse }: SidebarContentProps) {
  const navigate = useNavigate();
  const location = useLocation();
  const feedback = useFeedback();
  const { me, info } = useSession();
  const { mounts, loading, error, load } = useMounts();
  const showHidden = usePreferences((state) => state.showHidden);
  const mountOrder = usePreferences((state) => state.mountOrder);
  const setKindMountOrder = usePreferences((state) => state.setKindMountOrder);
  const resetMountOrder = usePreferences((state) => state.resetMountOrder);

  const [collapsedKinds, setCollapsedKinds] = useState<Record<string, boolean>>({});
  const [expandedMounts, setExpandedMounts] = useState<Record<string, boolean>>({});
  const [mountChildren, setMountChildren] = useState<Record<string, WorkspaceNode[]>>({});
  const [expandedKeys, setExpandedKeys] = useState<React.Key[]>([]);

  useEffect(() => {
    if (!useMounts.getState().loaded) void load();
  }, [load]);

  const orderedMounts = useMemo(
    () => sortMountsByPreference(mounts, mountOrder),
    [mountOrder, mounts],
  );

  const groupedMounts = useMemo(() => {
    return KIND_ORDER.flatMap((kind) => {
      const matched = orderedMounts.filter((mount) => mount.kind === kind);
      return matched.length ? [{ kind, items: matched }] : [];
    });
  }, [orderedMounts]);

  // 切换“显示隐藏文件”后收起目录树，避免缓存失效目录
  const firstHiddenSync = useRef(true);
  useEffect(() => {
    if (firstHiddenSync.current) {
      firstHiddenSync.current = false;
      return;
    }
    setMountChildren({});
    setExpandedMounts({});
    setExpandedKeys([]);
  }, [showHidden]);

  const query = new URLSearchParams(location.search);
  const currentPath = normalizePath(query.get('path') || '/');
  const currentMount = pathMount(currentPath, orderedMounts);
  const allNodes = useMemo(() => Object.values(mountChildren).flat(), [mountChildren]);
  const selectedKeys = hasNode(allNodes, currentPath) ? [currentPath] : [];

  const admin = me?.user?.role === 'admin';
  const navItems: Array<{ to: string; icon: IconName; label: string; end?: boolean }> = useMemo(() => [
    { to: '/files', icon: 'folder', label: '文件空间', end: true },
    { to: '/shares', icon: 'share', label: '分享管理' },
    { to: '/trash', icon: 'trash', label: '回收站' },
    { to: '/account', icon: 'account', label: '账号与安全' },
    ...(admin ? [{ to: '/admin', icon: 'settings' as IconName, label: '系统管理' }] : []),
  ], [admin]);

  async function loadMountChildren(mountPath: string, readOnly: boolean) {
    try {
      const result = await api.tree(mountPath, showHidden);
      const children: WorkspaceNode[] = result.items.map((item: FileInfo) => {
        const p = normalizePath(item.path);
        const ro = Boolean(item.read_only || readOnly);
        return {
          key: p,
          path: p,
          readOnly: ro,
          title: <DroppableTreeNodeLabel path={p} label={item.name} readOnly={ro} />,
          icon: <AppIcon name="folder" size="sm" />,
          isLeaf: false,
        };
      });
      setMountChildren((prev) => ({ ...prev, [mountPath]: children }));
    } catch (reason) {
      feedback.error(reason, `目录 ${mountPath} 加载失败`);
    }
  }

  function toggleMountExpand(mountPath: string, readOnly: boolean) {
    const nextExpanded = !expandedMounts[mountPath];
    setExpandedMounts((prev) => ({ ...prev, [mountPath]: nextExpanded }));
    if (nextExpanded && !mountChildren[mountPath]) {
      void loadMountChildren(mountPath, readOnly);
    }
  }

  async function loadTreeNode(mountPath: string, node: WorkspaceNode): Promise<void> {
    if (!node.path || node.isLeaf || node.children?.length) return;
    try {
      const result = await api.tree(node.path, showHidden);
      const children: WorkspaceNode[] = result.items.map((item: FileInfo) => {
        const p = normalizePath(item.path);
        const ro = Boolean(item.read_only || node.readOnly);
        return {
          key: p,
          path: p,
          readOnly: ro,
          title: <DroppableTreeNodeLabel path={p} label={item.name} readOnly={ro} />,
          icon: <AppIcon name="folder" size="sm" />,
          isLeaf: false,
        };
      });
      setMountChildren((prev) => ({
        ...prev,
        [mountPath]: updateNode(prev[mountPath] || [], node.key, children, !children.length),
      }));
    } catch (reason) {
      feedback.error(reason, `目录 ${node.path} 加载失败`);
      setMountChildren((prev) => ({
        ...prev,
        [mountPath]: updateNode(prev[mountPath] || [], node.key, [{
          key: `error:${node.key}`,
          title: <span className="tree-error">加载失败，重新展开可重试</span>,
          selectable: false,
          isLeaf: true,
        }], false),
      }));
    }
  }

  function toggleExpanded(key: React.Key, expand?: boolean) {
    setExpandedKeys((current) => {
      const open = current.includes(key);
      const next = expand ?? !open;
      if (next === open) return current;
      return next ? [...current, key] : current.filter((item) => item !== key);
    });
  }

  function handleNodeClick(node: WorkspaceNode) {
    if (!node.path) return;
    if (node.path === currentPath) {
      if (!node.isLeaf) toggleExpanded(node.key);
      return;
    }
    if (!node.isLeaf) toggleExpanded(node.key, true);
    goFiles(node.path);
  }

  function goFiles(path: string) {
    navigate(`/files?path=${encodeURIComponent(path)}`);
    onNavigate?.();
  }

  function moveMountByOffset(kind: string, index: number, delta: number) {
    const group = groupedMounts.find((item) => item.kind === kind);
    if (!group) return;
    const nextIndex = index + delta;
    if (nextIndex < 0 || nextIndex >= group.items.length) return;
    const paths = group.items.map((item) => normalizePath(item.path));
    setKindMountOrder(kind, arrayMove(paths, index, nextIndex));
    feedback.success('已更新空间排序');
  }

  return (
    <div className="sidebar-inner">
      <div className="brand-block">
        <BrandMark branding={info?.branding} variant="sidebar" />
        <div className="brand-copy">
          <strong>{info?.branding?.name || '文件管理'}</strong>
          <span>{info?.branding?.subtitle || '自托管文件空间'}</span>
        </div>
        {onToggleCollapse ? (
          <Button
            type="text"
            size="small"
            className="sidebar-collapse-btn"
            icon={<AppIcon name={collapsed ? 'menuUnfold' : 'menuFold'} size="sm" />}
            aria-label={collapsed ? '展开侧栏' : '折叠侧栏'}
            aria-expanded={!collapsed}
            title={collapsed ? '展开侧栏' : '折叠侧栏'}
            onClick={onToggleCollapse}
          />
        ) : null}
      </div>

      <nav className="primary-nav" aria-label="主导航">
        {navItems.filter((item) => !onNavigate || item.to === '/account' || item.to === '/admin').map((item) => (
          <NavLink
            key={item.to}
            to={item.to}
            end={item.end}
            className={({ isActive }) => `nav-item${isActive ? ' active' : ''}`}
            title={collapsed ? item.label : undefined}
            aria-label={collapsed ? item.label : undefined}
            onClick={onNavigate}
          >
            <AppIcon name={item.icon} size="md" />
            <span>{item.label}</span>
          </NavLink>
        ))}
      </nav>

      <div className="sidebar-section">
        <div className="sidebar-section-heading">
          <span>存储空间</span>
          <Tooltip title="查看全部存储空间">
            <Button
              type="text"
              size="small"
              icon={<AppIcon name="allSpaces" size="sm" />}
              aria-label="查看全部存储空间"
              onClick={() => goFiles('/')}
            />
          </Tooltip>
        </div>

        <div className="sidebar-section-scroll">
          {loading ? <div className="sidebar-loading"><Spin size="small" /> 加载空间</div> : null}
          {error ? (
            <button type="button" className="sidebar-error" onClick={() => void load(true)}>
              {error}
              <span>重试</span>
            </button>
          ) : null}
          {!loading && !error && !orderedMounts.length ? (
            <div className="sidebar-empty">未返回可用存储空间</div>
          ) : null}

          {groupedMounts.map((group) => {
            const kindCollapsed = Boolean(collapsedKinds[group.kind]);
            const sortIds = group.items.map((mount) => `mount-sort:${normalizePath(mount.path)}`);
            return (
              <div className="sidebar-kind-group" key={group.kind}>
                <button
                  type="button"
                  className="sidebar-kind-header"
                  aria-expanded={!kindCollapsed}
                  onClick={() => setCollapsedKinds((prev) => ({ ...prev, [group.kind]: !prev[group.kind] }))}
                >
                  <span>{mountKindLabel(group.kind)}</span>
                  <small>{group.items.length}</small>
                </button>
                {!kindCollapsed ? (
                  <SortableContext items={sortIds} strategy={verticalListSortingStrategy}>
                    <div className="mount-sort-list">
                      {group.items.map((mount, index) => {
                        const mountPath = normalizePath(mount.path);
                        const isActiveMount = location.pathname.startsWith('/files') && currentMount?.path === mount.path && currentPath === mountPath;
                        return (
                          <SortableMountRow
                            key={mountPath}
                            mount={mount}
                            kind={group.kind}
                            index={index}
                            total={group.items.length}
                            active={isActiveMount}
                            expanded={Boolean(expandedMounts[mountPath])}
                            subtree={mountChildren[mountPath] || []}
                            expandedTreeKeys={expandedKeys}
                            selectedTreeKeys={selectedKeys}
                            onSelect={goFiles}
                            onToggleExpand={(path) => toggleMountExpand(path, Boolean(mount.read_only))}
                            onLoadTreeNode={(node) => loadTreeNode(mountPath, node)}
                            onExpandTreeKeys={setExpandedKeys}
                            onClickTreeNode={handleNodeClick}
                            onMoveByOffset={moveMountByOffset}
                            onResetOrder={() => {
                              resetMountOrder();
                              feedback.success('已恢复默认空间排序');
                            }}
                          />
                        );
                      })}
                    </div>
                  </SortableContext>
                ) : null}
              </div>
            );
          })}
        </div>
      </div>

      <div className="sidebar-help">
        <span>提示</span>
        <p>拖入文件即可上传；拖拽文件可移动目录；按 <kbd>?</kbd> 查看快捷键。</p>
      </div>
      <div className="sidebar-user">
        <div className="user-avatar">{(me?.user?.display_name || me?.user?.username || 'U').slice(0, 1)}</div>
        <div className="user-copy">
          <strong>{me?.user?.display_name || me?.user?.username}</strong>
          <span>{admin ? '系统管理员' : me?.groups?.[0]?.display_name || me?.groups?.[0]?.name || '平台用户'}</span>
        </div>
        <Typography.Text className="visually-hidden">{me?.user?.email}</Typography.Text>
      </div>
    </div>
  );
}

export default function Sidebar() {
  const collapsed = usePreferences((state) => state.sidebarCollapsed);
  const setCollapsed = usePreferences((state) => state.setSidebarCollapsed);
  const width = usePreferences((state) => state.sidebarWidth);
  const setWidth = usePreferences((state) => state.setSidebarWidth);

  function startResize(event: ReactPointerEvent<HTMLDivElement>) {
    if (event.button !== 0) return;
    event.preventDefault();
    const handle = event.currentTarget;
    const startX = event.clientX;
    const startWidth = width;
    let latest = startWidth;
    handle.setPointerCapture(event.pointerId);
    document.body.classList.add('sidebar-resizing');
    const move = (moveEvent: PointerEvent) => {
      latest = startWidth + moveEvent.clientX - startX;
      setWidth(latest, false);
    };
    const end = () => {
      handle.removeEventListener('pointermove', move);
      handle.removeEventListener('pointerup', end);
      handle.removeEventListener('pointercancel', end);
      document.body.classList.remove('sidebar-resizing');
      setWidth(latest, true);
    };
    handle.addEventListener('pointermove', move);
    handle.addEventListener('pointerup', end);
    handle.addEventListener('pointercancel', end);
  }

  function resizeByKey(event: ReactKeyboardEvent<HTMLDivElement>) {
    const step = event.shiftKey ? 48 : 16;
    if (event.key === 'ArrowLeft') setWidth(width - step);
    else if (event.key === 'ArrowRight') setWidth(width + step);
    else if (event.key === 'Home') setWidth(SIDEBAR_MIN_WIDTH);
    else if (event.key === 'End') setWidth(SIDEBAR_MAX_WIDTH);
    else return;
    event.preventDefault();
  }

  return (
    <aside className={`app-sidebar${collapsed ? ' collapsed' : ''}`}>
      <SidebarContent collapsed={collapsed} onToggleCollapse={() => setCollapsed(!collapsed)} />
      {!collapsed ? (
        <div
          className="sidebar-resizer"
          role="separator"
          aria-orientation="vertical"
          aria-label="拖动调整侧栏宽度，双击恢复默认"
          aria-valuemin={SIDEBAR_MIN_WIDTH}
          aria-valuemax={SIDEBAR_MAX_WIDTH}
          aria-valuenow={width}
          title="拖动调整宽度，双击恢复默认"
          tabIndex={0}
          onPointerDown={startResize}
          onDoubleClick={() => setWidth(SIDEBAR_DEFAULT_WIDTH)}
          onKeyDown={resizeByKey}
        />
      ) : null}
    </aside>
  );
}

export function MobileSidebar({ open, onClose }: { open: boolean; onClose: () => void }) {
  return (
    <Drawer
      open={open}
      onClose={onClose}
      placement="bottom"
      height="min(80dvh, 640px)"
      rootClassName="mobile-sidebar-drawer"
      title="工作区导航"
    >
      <SidebarContent onNavigate={onClose} />
    </Drawer>
  );
}
