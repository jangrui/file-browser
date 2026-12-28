import { useMemo, useState } from 'react';
import type { KeyboardEvent as ReactKeyboardEvent, PointerEventHandler } from 'react';
import { useDraggable, useDroppable } from '@dnd-kit/core';
import { Button, Checkbox, Dropdown } from 'antd';
import type { MenuProps } from 'antd';
import { useMounts } from '../../store/mounts';
import type { FileInfo } from '../../types';
import { filePath, formatBytes, isBrowserSafeImage, normalizePath, parentPath } from '../../utils';
import { useWorkspaceDnd } from '../dnd/WorkspaceDndProvider';
import { validateFileDrop } from '../dnd/validation';
import FileIcon from '../FileIcon';
import { AppIcon } from '../ui/AppIcon';

function FileGridCard({
  item,
  index,
  currentPath,
  readOnly,
  selected,
  selectedItems,
  thumbEnabled,
  showParentPath,
  contextItems,
  onToggleSelected,
  onSelectForContext,
  onOpenItem,
  onRowKeyDown,
  onExternalDropToFolder,
}: {
  item: FileInfo;
  index: number;
  currentPath: string;
  readOnly: boolean;
  selected: boolean;
  selectedItems: FileInfo[];
  thumbEnabled: boolean;
  showParentPath: boolean;
  contextItems: MenuProps['items'];
  onToggleSelected: (item: FileInfo, checked?: boolean) => void;
  onSelectForContext: (item: FileInfo) => void;
  onOpenItem: (item: FileInfo) => void;
  onRowKeyDown: (event: ReactKeyboardEvent<HTMLElement>, item: FileInfo, index: number) => void;
  onExternalDropToFolder: (event: React.DragEvent<HTMLElement>, folderPath: string) => void;
}) {
  const { activeDrag } = useWorkspaceDnd();
  const mounts = useMounts((state) => state.mounts);
  const [nativeDragOver, setNativeDragOver] = useState(false);
  const [thumbFailed, setThumbFailed] = useState(false);

  const itemPath = normalizePath(filePath(item, currentPath));
  const itemReadOnly = readOnly || Boolean(item.read_only);
  const sources = useMemo(() => {
    return selected && selectedItems.length ? selectedItems : [item];
  }, [item, selected, selectedItems]);

  const { attributes, listeners, setNodeRef: setDragRef, isDragging } = useDraggable({
    id: `grid-drag:${itemPath}`,
    data: {
      type: 'file-move',
      sources,
      sourcePath: itemPath,
    },
    disabled: itemReadOnly,
  });

  const { setNodeRef: setDropRef, isOver } = useDroppable({
    id: `grid-drop:${itemPath}`,
    data: item.is_dir
      ? {
        accept: 'file-move',
        destPath: itemPath,
        readOnly: itemReadOnly,
        label: item.name,
      }
      : undefined,
    disabled: !item.is_dir || activeDrag?.type !== 'file-move',
  });

  const validation = useMemo(() => {
    if (!item.is_dir || !isOver || activeDrag?.type !== 'file-move') return null;
    return validateFileDrop(activeDrag.sources, itemPath, itemReadOnly, mounts);
  }, [activeDrag, isOver, item.is_dir, itemPath, itemReadOnly, mounts]);

  const setCombinedRef = (el: HTMLElement | null) => {
    setDragRef(el);
    setDropRef(el);
  };

  const thumbnail = !item.is_dir && thumbEnabled && isBrowserSafeImage(item) && !thumbFailed
    ? `/api/v1/thumb?path=${encodeURIComponent(itemPath)}&size=256`
    : null;

  const cardClassName = [
    'file-card',
    selected ? 'is-selected' : '',
    isDragging ? 'is-drag-source' : '',
    validation ? (validation.valid ? 'is-drop-target' : 'is-drop-invalid') : '',
    nativeDragOver ? (itemReadOnly ? 'is-drop-invalid' : 'is-drop-target') : '',
  ]
    .filter(Boolean)
    .join(' ');

  return (
    <article
      ref={setCombinedRef}
      className={cardClassName}
      role="listitem"
      tabIndex={0}
      data-file-index={index}
      onPointerDown={itemReadOnly ? undefined : (listeners?.onPointerDown as PointerEventHandler<HTMLElement> | undefined)}
      onContextMenu={() => onSelectForContext(item)}
      onKeyDown={(event) => {
        // 内部控件和菜单弹层冒泡上来的按键不当作卡片操作。
        if (event.target === event.currentTarget) onRowKeyDown(event, item, index);
      }}
      onDoubleClick={() => onOpenItem(item)}
      onDragOver={(event) => {
        if (item.is_dir && event.dataTransfer.types.includes('Files')) {
          event.preventDefault();
          event.stopPropagation();
          setNativeDragOver(true);
        }
      }}
      onDragLeave={() => {
        if (nativeDragOver) setNativeDragOver(false);
      }}
      onDrop={(event) => {
        if (item.is_dir && event.dataTransfer.files?.length) {
          event.preventDefault();
          event.stopPropagation();
          setNativeDragOver(false);
          onExternalDropToFolder(event, itemPath);
        }
      }}
    >
      <div className="file-card-preview">
        {thumbnail ? (
          <img
            src={thumbnail}
            alt=""
            loading="lazy"
            onError={() => setThumbFailed(true)}
          />
        ) : null}
        <div className="file-card-icon"><FileIcon file={item} size={36} /></div>
        <Checkbox
          checked={selected}
          aria-label={`选择 ${item.name}`}
          onChange={(event) => onToggleSelected(item, event.target.checked)}
        />
        {!itemReadOnly ? (
          <button
            type="button"
            className="file-drag-grip"
            aria-label={`拖拽移动 ${item.name}`}
            title="拖拽移动"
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
        ) : null}
      </div>
      <Dropdown
        menu={{ items: contextItems }}
        trigger={['click']}
        autoFocus
        onOpenChange={(open) => {
          if (open) onSelectForContext(item);
        }}
      >
        <Button
          type="text"
          size="small"
          className="file-card-more"
          icon={<AppIcon name="more" size="sm" />}
          aria-label={`更多操作：${item.name}`}
          onPointerDown={(event) => event.stopPropagation()}
          onKeyDown={(event) => {
            // Tab、Esc 要放行给菜单。
            if (event.key === 'Enter' || event.key === ' ') event.stopPropagation();
          }}
          onDoubleClick={(event) => event.stopPropagation()}
          onClick={(event) => {
            event.stopPropagation();
            onSelectForContext(item);
          }}
        />
      </Dropdown>
      <button type="button" className="file-card-name" onClick={() => onOpenItem(item)}>
        {item.name}
      </button>
      {showParentPath
        ? <span className="file-result-path" title={parentPath(itemPath)}>{parentPath(itemPath)}</span>
        : <span className="file-card-meta">{item.is_dir ? '文件夹' : formatBytes(item.size)}</span>}
    </article>
  );
}

export function FileGridView({
  items,
  currentPath,
  readOnly,
  selectedKeys,
  selectedItems,
  thumbEnabled,
  showParentPath,
  contextItems,
  onToggleSelected,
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
  thumbEnabled: boolean;
  showParentPath: boolean;
  contextItems: MenuProps['items'];
  onToggleSelected: (item: FileInfo, checked?: boolean) => void;
  onSelectForContext: (item: FileInfo) => void;
  onOpenItem: (item: FileInfo) => void;
  onRowKeyDown: (event: ReactKeyboardEvent<HTMLElement>, item: FileInfo, index: number) => void;
  onExternalDropToFolder: (event: React.DragEvent<HTMLElement>, folderPath: string) => void;
}) {
  return (
    <Dropdown menu={{ items: contextItems }} trigger={['contextMenu']}>
      <div className="file-grid" role="list">
        {items.map((item, index) => {
          const path = normalizePath(filePath(item, currentPath));
          return (
            <FileGridCard
              key={path}
              item={item}
              index={index}
              currentPath={currentPath}
              readOnly={readOnly}
              selected={selectedKeys.includes(path)}
              selectedItems={selectedItems}
              thumbEnabled={thumbEnabled}
              showParentPath={showParentPath}
              contextItems={contextItems}
              onToggleSelected={onToggleSelected}
              onSelectForContext={onSelectForContext}
              onOpenItem={onOpenItem}
              onRowKeyDown={onRowKeyDown}
              onExternalDropToFolder={onExternalDropToFolder}
            />
          );
        })}
      </div>
    </Dropdown>
  );
}
