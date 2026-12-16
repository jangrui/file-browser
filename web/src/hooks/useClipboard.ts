import { useCallback, useState } from 'react';
import { useFeedback } from './useFeedback';

export async function copyToClipboard(text: string): Promise<void> {
  if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(text);
    return;
  }
  throw new Error('浏览器未允许写入剪贴板');
}

export function useClipboard() {
  const feedback = useFeedback();
  const [copiedKey, setCopiedKey] = useState<string | null>(null);

  const copy = useCallback(
    async (text: string, successMessage = '已复制到剪贴板', key = 'default') => {
      try {
        await copyToClipboard(text);
        setCopiedKey(key);
        feedback.success(successMessage);
        window.setTimeout(() => {
          setCopiedKey((current) => (current === key ? null : current));
        }, 1600);
        return true;
      } catch (reason) {
        feedback.error(reason, '复制失败');
        return false;
      }
    },
    [feedback],
  );

  return { copy, copiedKey };
}
