import { Alert, Input, Modal } from 'antd';

export type NameMode = 'mkdir' | 'touch' | 'rename';

export interface NameDialogState {
  mode: NameMode;
  itemName?: string;
}

export function NameDialog({
  dialog,
  value,
  error,
  submitting,
  onChange,
  onSubmit,
  onCancel,
}: {
  dialog: NameDialogState | null;
  value: string;
  error: string | null;
  submitting: boolean;
  onChange: (value: string) => void;
  onSubmit: () => void;
  onCancel: () => void;
}) {
  return (
    <Modal
      open={Boolean(dialog)}
      wrapClassName="file-name-dialog"
      destroyOnHidden
      title={dialog?.mode === 'rename' ? '重命名' : dialog?.mode === 'touch' ? '新建文件' : '新建文件夹'}
      okText={dialog?.mode === 'rename' ? '保存' : '创建'}
      cancelText="取消"
      confirmLoading={submitting}
      onOk={onSubmit}
      onCancel={onCancel}
    >
      <p className="dialog-hint">
        名称允许汉字、字母、数字、点、下划线和连字符，且不能以点或连字符开头。
      </p>
      <Input
        aria-label={dialog?.mode === 'rename' ? '新名称' : '名称'}
        autoFocus
        value={value}
        status={error ? 'error' : undefined}
        onChange={(event) => onChange(event.target.value)}
        onPressEnter={onSubmit}
        placeholder={dialog?.mode === 'rename' ? '输入新名称' : '输入名称'}
      />
      {error ? <Alert className="dialog-error" type="error" showIcon message={error} /> : null}
    </Modal>
  );
}
