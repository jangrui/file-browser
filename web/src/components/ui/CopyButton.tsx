import { Button } from 'antd';
import type { ButtonProps } from 'antd';
import { useClipboard } from '../../hooks/useClipboard';
import { AppIcon } from './AppIcon';

export function CopyButton({
  text,
  successMessage = '已复制',
  label = '复制',
  ...rest
}: {
  text: string;
  successMessage?: string;
  label?: string;
} & Omit<ButtonProps, 'onClick' | 'icon'>) {
  const { copy, copiedKey } = useClipboard();
  const copied = copiedKey === 'btn';

  return (
    <Button
      {...rest}
      icon={<AppIcon name={copied ? 'check' : 'copy'} size="sm" />}
      onClick={() => void copy(text, successMessage, 'btn')}
    >
      {copied ? '已复制' : label}
    </Button>
  );
}
