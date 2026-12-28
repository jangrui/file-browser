import { Button, Space } from 'antd';
import { AppIcon } from '../ui/AppIcon';

export function FileSelectionBar({
  count,
  readOnly,
  onCopy,
  onMove,
  onShare,
  onDownload,
  onDelete,
  onClear,
}: {
  count: number;
  readOnly: boolean;
  onCopy: () => void;
  onMove: () => void;
  onShare: () => void;
  onDownload: () => void;
  onDelete: () => void;
  onClear: () => void;
}) {
  if (!count) return null;

  return (
    <div className="selection-bar" role="status" aria-live="polite">
      <strong>已选择 {count} 项<span className="selection-hint">（可拖拽到目标文件夹移动）</span></strong>
      <Space wrap size={4}>
        <Button size="small" type="text" icon={<AppIcon name="copy" size="sm" />} onClick={onCopy}>复制</Button>
        <Button size="small" type="text" icon={<AppIcon name="move" size="sm" />} disabled={readOnly} onClick={onMove}>移动</Button>
        <Button size="small" type="text" icon={<AppIcon name="share" size="sm" />} disabled={readOnly} onClick={onShare}>共享</Button>
        <Button size="small" type="text" icon={<AppIcon name="download" size="sm" />} onClick={onDownload}>下载</Button>
        <Button size="small" type="text" danger icon={<AppIcon name="trash" size="sm" />} disabled={readOnly} onClick={onDelete}>删除</Button>
        <Button size="small" type="text" onClick={onClear}>取消选择</Button>
      </Space>
    </div>
  );
}
