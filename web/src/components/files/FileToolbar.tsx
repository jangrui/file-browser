import type { RefObject } from 'react';
import { Button, Dropdown, Input, Segmented, Select, Space, Tooltip } from 'antd';
import type { InputRef, MenuProps } from 'antd';
import type { FilesSortField, FilesViewMode, SortOrder } from '../../store/preferences';
import { AppIcon } from '../ui/AppIcon';

export function FileToolbar({
  readOnly,
  hasItems,
  selectedCount,
  showHidden,
  searchDraft,
  sort,
  order,
  view,
  contextItems,
  searchInputRef,
  onUploadFiles,
  onUploadFolder,
  onCreateFolder,
  onCreateFile,
  onDownload,
  onToggleHidden,
  onSearchDraftChange,
  onSearchSubmit,
  onSortChange,
  onToggleOrder,
  onViewChange,
}: {
  readOnly: boolean;
  hasItems: boolean;
  selectedCount: number;
  showHidden: boolean;
  searchDraft: string;
  sort: FilesSortField;
  order: SortOrder;
  view: FilesViewMode;
  contextItems: MenuProps['items'];
  searchInputRef: RefObject<InputRef>;
  onUploadFiles: () => void;
  onUploadFolder: () => void;
  onCreateFolder: () => void;
  onCreateFile: () => void;
  onDownload: () => void;
  onToggleHidden: () => void;
  onSearchDraftChange: (value: string) => void;
  onSearchSubmit: () => void;
  onSortChange: (sort: FilesSortField) => void;
  onToggleOrder: () => void;
  onViewChange: (view: FilesViewMode) => void;
}) {
  return (
    <div className="file-toolbar">
      <Space wrap size={8} className="toolbar-main">
        <Dropdown
          menu={{
            items: [
              { key: 'file', label: '上传文件', icon: <AppIcon name="upload" size="sm" />, onClick: onUploadFiles },
              { key: 'folder', label: '上传文件夹', icon: <AppIcon name="folderAdd" size="sm" />, onClick: onUploadFolder },
            ],
          }}
          disabled={readOnly}
          trigger={['click']}
        >
          <Button type="primary" aria-label="上传" icon={<AppIcon name="cloudUpload" size="md" />} disabled={readOnly}>
            上传
          </Button>
        </Dropdown>
        <Dropdown
          trigger={['click']}
          disabled={readOnly}
          menu={{ items: [
            { key: 'folder', label: '新建文件夹', icon: <AppIcon name="folderAdd" size="sm" />, onClick: onCreateFolder },
            { key: 'file', label: '新建文件', icon: <AppIcon name="fileAdd" size="sm" />, onClick: onCreateFile },
          ] }}
        >
          <Button aria-label="新建" icon={<AppIcon name="plus" size="sm" />} disabled={readOnly}>新建</Button>
        </Dropdown>
        <Button icon={<AppIcon name="download" size="sm" />} disabled={!hasItems && !selectedCount} onClick={onDownload}>
          下载
        </Button>
        <Dropdown menu={{ items: contextItems }} trigger={['click']} disabled={!selectedCount}>
          <Button icon={<AppIcon name="more" size="sm" />} disabled={!selectedCount}>
            批量操作
          </Button>
        </Dropdown>
        <Dropdown
          trigger={['click']}
          menu={{
            items: [{
              key: 'hidden',
              label: showHidden ? '关闭隐藏文件显示' : '显示隐藏文件',
              icon: <AppIcon name={showHidden ? 'eye' : 'eyeOff'} size="sm" />,
              onClick: onToggleHidden,
            }],
          }}
        >
          <Button aria-label="更多文件显示选项" title="更多文件显示选项" icon={<AppIcon name="more" size="sm" />} />
        </Dropdown>
      </Space>

      <div className="toolbar-secondary">
        <Input
          ref={searchInputRef}
          allowClear
          className="file-search"
          prefix={<AppIcon name="search" size="sm" />}
          placeholder="搜索当前目录及子目录"
          value={searchDraft}
          onChange={(event) => onSearchDraftChange(event.target.value)}
          onPressEnter={onSearchSubmit}
          aria-label="搜索文件"
        />
        <Button icon={<AppIcon name="search" size="sm" />} onClick={onSearchSubmit}>搜索</Button>
        <Select<FilesSortField>
          value={sort}
          onChange={onSortChange}
          options={[
            { value: 'name', label: '按名称' },
            { value: 'mtime', label: '按修改时间' },
            { value: 'size', label: '按大小' },
          ]}
          aria-label="排序字段"
        />
        <Tooltip title={order === 'asc' ? '升序' : '降序'}>
          <Button
            icon={<AppIcon name={order === 'asc' ? 'arrowUp' : 'arrowDown'} size="sm" />}
            aria-label={order === 'asc' ? '切换为降序' : '切换为升序'}
            onClick={onToggleOrder}
          />
        </Tooltip>
        <Segmented
          value={view}
          onChange={(value) => onViewChange(value as FilesViewMode)}
          options={[
            { value: 'list', label: '列表' },
            { value: 'grid', label: '网格' },
          ]}
        />
      </div>
    </div>
  );
}
