import { AppIcon } from '../ui/AppIcon';

export function DropZoneOverlay({
  visible,
  readOnly,
  targetPath,
}: {
  visible: boolean;
  readOnly: boolean;
  targetPath: string;
}) {
  if (!visible) return null;

  return (
    <div className={`drop-overlay${readOnly ? ' is-readonly' : ''}`} aria-hidden="true">
      <AppIcon name={readOnly ? 'stop' : 'cloudUpload'} size={44} />
      <strong>{readOnly ? '当前空间为只读，无法上传' : `释放以上传到 ${targetPath}`}</strong>
      <span>{readOnly ? '请先切换到可写目录（如个人空间或授权用户组）' : '支持多文件与文件夹，自动保留相对目录结构'}</span>
    </div>
  );
}
