import { createContext, useContext, useMemo, useState } from 'react';
import type { HTMLAttributes, KeyboardEvent as ReactKeyboardEvent, PointerEventHandler } from 'react';
import { useDraggable, useDroppable } from '@dnd-kit/core';
import { Button, Dropdown, Grid, Table, Tag } from 'antd';
import type { MenuProps, TableColumnsType } from 'antd';
import { useMounts } from '../../store/mounts';
import type { FileInfo } from '../../types';
import { filePath, formatBytes, formatDate, normalizePath, parentPath } from '../../utils';
import { useWorkspaceDnd } from '../dnd/WorkspaceDndProvider';
import { validateFileDrop } from '../dnd/validation';
import FileIcon from '../FileIcon';
import { AppIcon } from '../ui/AppIcon';

interface RowDndContextValue {
  currentPath: string;
  readOnly: boolean;
  itemsByPath: Map<string, FileInfo>;
  selectedItems: FileInfo[];
  onExternalDropToFolder: (event: React.DragEvent<HTMLElement>, folderPath: string) => void;
}

const RowDndContext = createContext<RowDndContextValue | null>(null);

interface DraggableRowProps extends HTMLAttributes<HTMLTableRowElement> {
  'data-row-key'?: string;
}

function DraggableDroppableTableRow({ children, className, ...rest }: DraggableRowProps) {
  const ctx = useContext(RowDndContext);
  const { activeDrag } = useWorkspaceDnd();
  const mounts = useMounts((state) => state.mounts);
  const [nativeDragOver, setNativeDragOver] = useState(false);

  const rowKey = String(rest['data-row-key'] || '');
  const item = ctx?.itemsByPath.get(rowKey);
  const itemPath = item ? normalizePath(filePath(item, ctx?.currentPath || '/')) : rowKey;
  const itemReadOnly = Boolean(ctx?.readOnly || item?.read_only);
  const dragSources = useMemo(() => {
    if (!item || !ctx) return [];
    const isSelected = ctx.selectedItems.some((selected) => normalizePath(filePath(selected, ctx.currentPath)) === itemPath);
    return isSelected && ctx.selectedItems.length ? ctx.selectedItems : [item];
  }, [ctx, item, itemPath]);

  const { attributes, listeners, setNodeRef: setDragRef, isDragging } = useDraggable({
    id: `file-drag:${itemPath}`,
    data: item
      ? {
        type: 'file-move',
        sources: dragSources,
        sourcePath: itemPath,
      }
      : undefined,
    disabled: !item || itemReadOnly,
  });

  const { setNodeRef: setDropRef, isOver } = useDroppable({
    id: `folder-drop:${itemPath}`,
    data: item?.is_dir
      ? {
        accept: 'file-move',
        destPath: itemPath,
        readOnly: itemReadOnly,
        label: item.name,
      }
      : undefined,
    disabled: !item?.is_dir || activeDrag?.type !== 'file-move',
  });

  const validation = useMemo(() => {
    if (!item?.is_dir || !isOver || activeDrag?.type !== 'file-move') return null;
    return validateFileDrop(activeDrag.sources, itemPath, itemReadOnly, mounts);
  }, [activeDrag, isOver, item?.is_dir, itemPath, itemReadOnly, mounts]);

  const setCombinedRef = (el: HTMLTableRowElement | null) => {
    setDragRef(el);
    setDropRef(el);
  };

  const rowClassName = [
    className || '',
    isDragging ? 'is-drag-source' : '',
    validation ? (validation.valid ? 'is-drop-target' : 'is-drop-invalid') : '',
    nativeDragOver ? (itemReadOnly ? 'is-drop-invalid' : 'is-drop-target') : '',
  ]
    .filter(Boolean)
    .join(' ');

  return (
    <tr
      {...rest}
      {...(item && !itemReadOnly ? { onPointerDown: listeners?.onPointerDown as PointerEventHandler<HTMLTableRowElement> | undefined } : {})}
      ref={setCombinedRef}
      className={rowClassName}
      data-drag-attributes={item && !itemReadOnly ? attributes['aria-roledescription'] : undefined}
      onDragOver={(event) => {
        rest.onDragOver?.(event);
        if (item?.is_dir && event.dataTransfer.types.includes('Files')) {
          event.preventDefault();
          event.stopPropagation();
          setNativeDragOver(true);
        }
      }}
      onDragLeave={(event) => {
        rest.onDragLeave?.(event);
        if (nativeDragOver) setNativeDragOver(false);
      }}
      onDrop={(event) => {
        if (item?.is_dir && event.dataTransfer.files?.length && ctx) {
          event.preventDefault();
          event.stopPropagation();
          setNativeDragOver(false);
          ctx.onExternalDropToFolder(event, itemPath);
          return;
        }
        rest.onDrop?.(event);
      }}
    >
      {children}
    </tr>
  );
}

function GripHandle({ item, currentPath, selectedItems, readOnly }: {
  item: FileInfo;
  currentPath: string;
  selectedItems: FileInfo[];
  readOnly: boolean;
}) {
  const itemPath = normalizePath(filePath(item, currentPath));
  const itemReadOnly = readOnly || Boolean(item.read_only);
  const sources = useMemo(() => {
    const isSelected = selectedItems.some((s) => normalizePath(filePath(s, currentPath)) === itemPath);
    return isSelected && selectedItems.length ? selectedItems : [item];
  }, [currentPath, item, itemPath, selectedItems]);

  const { attributes, listeners, setNodeRef } = useDraggable({
    id: `file-grip:${itemPath}`,
    data: {
      type: 'file-move',
      sources,
      sourcePath: itemPath,
    },
    disabled: itemReadOnly,
  });

  if (itemReadOnly) return null;

  return (
    <button
      ref={setNodeRef}
      type="button"
      className="file-drag-grip"
      aria-label={`拖拽移动 ${item.name}`}
      title="拖拽移动到其他文件夹（或使用快捷键 / 操作菜单）"
      onClick={(event) => event.stopPropagation()}
      {...attributes}
      {...listeners}
      onPointerDown={(event) => {
        event.stopPropagation();
        (listeners?.onPointerDown as PointerEventHandler<HTMLButtonElement> | undefined)?.(event);
      }}
    >
      <AppIcon name="grip" size="xs" />
    </button>
  );
}

export function FileTableView({
  items,
  currentPath,
  readOnly,
  selectedKeys,
  selectedItems,
  searchTerm,
  contextItems,
  onSelectKeysChange,
  onSelectForContext,
  onOpenItem,
  onRowKeyDown,
  onExternalDropToFolder,
}: {
  items: FileInfo[];
  currentPath: string;
  readOnly: boolean;
  selectedKeys: string[];
  selectedItems: FileInfo[];
  searchTerm: string;
  contextItems: MenuProps['items'];
  onSelectKeysChange: (keys: string[]) => void;
  onSelectForContext: (item: FileInfo) => void;
  onOpenItem: (item: FileInfo) => void;
  onRowKeyDown: (event: ReactKeyboardEvent<HTMLElement>, item: FileInfo, index: number) => void;
  onExternalDropToFolder: (event: React.DragEvent<HTMLElement>, folderPath: string) => void;
}) {
  const rowPath = (item: FileInfo) => normalizePath(filePath(item, currentPath));
  // 窄屏不做横向滚动：大小和时间并到文件名下方一行。
  const compact = Grid.useBreakpoint().md === false;

  const itemsByPath = useMemo(() => {
    const map = new Map<string, FileInfo>();
    for (const item of items) {
      map.set(normalizePath(filePath(item, currentPath)), item);
    }
    return map;
  }, [currentPath, items]);

  const columns: TableColumnsType<FileInfo> = [
    {
      title: '名称',
      dataIndex: 'name',
      key: 'name',
      ellipsis: true,
      render: (_value, item) => (
        <div className="file-row-name-wrap">
          <GripHandle
            item={item}
            currentPath={currentPath}
            selectedItems={selectedItems}
            readOnly={readOnly}
          />
          <div className="file-row-label">
            <button type="button" className="file-name-button" title={item.name} onClick={() => onOpenItem(item)}>
              <FileIcon file={item} />
              <span>{item.name}</span>
              {item.read_only ? <Tag bordered={false}>只读</Tag> : null}
            </button>
            {compact ? (
              <div className="file-row-meta">
                {item.is_dir ? '文件夹' : formatBytes(item.size)} · {formatDate(item.mod_time)}
              </div>
            ) : null}
            {searchTerm ? <div className="file-result-path" title={parentPath(rowPath(item))}>{parentPath(rowPath(item))}</div> : null}
          </div>
        </div>
      ),
    },
    {
      title: '大小',
      dataIndex: 'size',
      key: 'size',
      align: 'right',
      className: 'file-numeric',
      width: 96,
      render: (_value, item) => item.is_dir ? '—' : formatBytes(item.size),
    },
    {
      title: '修改时间',
      dataIndex: 'mod_time',
      key: 'mod_time',
      className: 'file-numeric',
      width: 170,
      render: (value: string) => formatDate(value),
    },
    {
      title: '所有者',
      dataIndex: 'owner',
      key: 'owner',
      width: 110,
      ellipsis: true,
      render: (value: string | undefined) => value || '—',
    },
    {
      title: '',
      key: 'actions',
      width: 54,
      align: 'right',
      fixed: 'right',
      render: (_value, item) => (
        <Dropdown
          menu={{ items: contextItems }}
          trigger={['click']}
          onOpenChange={(open) => {
            if (open) onSelectForContext(item);
          }}
        >
          <Button
            type="text"
            size="small"
            icon={<AppIcon name="more" size="sm" />}
            aria-label={`更多操作：${item.name}`}
            onClick={(event) => {
              event.stopPropagation();
              onSelectForContext(item);
            }}
          />
        </Dropdown>
      ),
    },
  ];

  const visibleColumns = compact
    ? columns.filter((column) => column.key === 'name' || column.key === 'actions')
    : columns;

  const rowDndValue = useMemo<RowDndContextValue>(() => ({
    currentPath,
    readOnly,
    itemsByPath,
    selectedItems,
    onExternalDropToFolder,
  }), [currentPath, itemsByPath, onExternalDropToFolder, readOnly, selectedItems]);

  return (
    <RowDndContext.Provider value={rowDndValue}>
      <Dropdown menu={{ items: contextItems }} trigger={['contextMenu']}>
        <Table<FileInfo>
          className="file-table"
          rowKey={rowPath}
          columns={visibleColumns}
          dataSource={items}
          pagination={false}
          size="middle"
          tableLayout="fixed"
          scroll={compact ? undefined : { x: 760 }}
          components={{ body: { row: DraggableDroppableTableRow } }}
          rowSelection={{
            selectedRowKeys: selectedKeys,
            onChange: (keys) => onSelectKeysChange(keys.map(String)),
            preserveSelectedRowKeys: false,
          }}
          onRow={(item, index) => ({
            tabIndex: 0,
            'data-file-index': index,
            onContextMenu: () => onSelectForContext(item),
            onDoubleClick: () => onOpenItem(item),
            onKeyDown: (event) => onRowKeyDown(event, item, index ?? 0),
          } as HTMLAttributes<HTMLElement> & { 'data-file-index': number })}
          locale={{ emptyText: searchTerm ? '没有匹配的文件' : '当前目录为空' }}
        />
      </Dropdown>
    </RowDndContext.Provider>
  );
}
