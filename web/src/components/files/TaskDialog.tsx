import { AutoComplete, Input, Modal, Select, Space } from 'antd';

export type TaskMode = 'copy' | 'move' | 'compress' | 'extract' | 'internal';

export function TaskDialog({
  mode,
  selectedCount,
  copyTargets,
  submitting,
  dest,
  compressionFormat,
  shareTarget,
  shareTargetId,
  directorySuggestions,
  groupOptions,
  onDestChange,
  onCompressionFormatChange,
  onShareTargetChange,
  onShareTargetIdChange,
  onSubmit,
  onCancel,
}: {
  mode: TaskMode | null;
  selectedCount: number;
  copyTargets: string[];
  submitting: boolean;
  dest: string;
  compressionFormat: string;
  shareTarget: 'group' | 'public' | 'user';
  shareTargetId: string;
  directorySuggestions: Array<{ value: string; label: string }>;
  groupOptions: Array<{ value: string; label: string }>;
  onDestChange: (value: string) => void;
  onCompressionFormatChange: (value: string) => void;
  onShareTargetChange: (value: 'group' | 'public' | 'user') => void;
  onShareTargetIdChange: (value: string) => void;
  onSubmit: () => void;
  onCancel: () => void;
}) {
  return (
    <Modal
      open={Boolean(mode)}
      title={
        mode === 'copy'
          ? '复制到'
          : mode === 'move'
            ? '移动到'
            : mode === 'compress'
              ? '压缩'
              : mode === 'extract'
                ? '解压'
                : '共享到内部空间'
      }
      okText={mode === 'internal' ? '提交共享' : '提交任务'}
      cancelText="取消"
      confirmLoading={submitting}
      onOk={onSubmit}
      onCancel={onCancel}
    >
      {mode === 'internal' ? (
        <Space direction="vertical" size={14} className="dialog-form">
          <label>
            <span>共享目标</span>
            <Select
              value={shareTarget}
              onChange={(value) => {
                onShareTargetChange(value as 'group' | 'public' | 'user');
                onShareTargetIdChange('');
                onDestChange('');
              }}
              options={[
                { value: 'group', label: '用户组' },
                { value: 'public', label: '全局公共空间' },
                { value: 'user', label: '指定用户' },
              ]}
            />
          </label>
          {shareTarget !== 'public' ? shareTarget === 'group' && groupOptions.length ? (
            <label>
              <span>目标用户组</span>
              <Select
                value={shareTargetId || undefined}
                onChange={onShareTargetIdChange}
                options={groupOptions}
                placeholder="选择用户组"
                showSearch
                optionFilterProp="label"
              />
            </label>
          ) : (
            <label>
              <span>{shareTarget === 'group' ? '目标用户组编号' : '接收方账号'}</span>
              <Input
                value={shareTargetId}
                onChange={(event) => onShareTargetIdChange(event.target.value)}
                placeholder={shareTarget === 'user' ? '输入账号' : '输入用户组编号'}
              />
            </label>
          ) : null}
          <label>
            <span>目标子目录（可选）</span>
            <Input
              value={dest}
              onChange={(event) => onDestChange(event.target.value)}
              placeholder="留空使用目标空间根目录"
            />
          </label>
        </Space>
      ) : (
        <Space direction="vertical" size={14} className="dialog-form">
          <p className="dialog-hint">
            当前选择 {selectedCount} 项。目录与文件操作将在后台异步执行。
          </p>
          {mode === 'compress' ? (
            <label>
              <span>压缩格式</span>
              <Select
                value={compressionFormat}
                onChange={onCompressionFormatChange}
                options={[
                  { value: 'zip', label: 'ZIP' },
                  { value: 'tar', label: 'TAR' },
                  { value: 'tar.gz', label: 'TAR.GZ' },
                ]}
              />
            </label>
          ) : null}
          <label>
            <span>
              {mode === 'extract'
                ? '解压到目录'
                : mode === 'compress'
                  ? '压缩包完整路径（可留空自动生成）'
                  : '目标目录'}
            </span>
            <AutoComplete
              value={dest}
              options={directorySuggestions}
              onChange={onDestChange}
              placeholder={mode === 'compress' ? '留空，或 /path/to/archive.zip' : '/path/to/destination'}
            />
          </label>
          {mode === 'copy' && copyTargets.length > 0 ? (
            <div>
              <strong>复制后的路径</strong>
              <ul style={{ maxHeight: 144, overflow: 'auto', overflowWrap: 'anywhere' }}>
                {copyTargets.map((target, index) => <li key={`${index}:${target}`}>{target}</li>)}
              </ul>
              <p className="dialog-hint">目标目录须已存在，遇到同名项目时任务停止。</p>
            </div>
          ) : null}
        </Space>
      )}
    </Modal>
  );
}
