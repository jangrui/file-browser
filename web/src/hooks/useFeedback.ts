import { App as AntApp } from 'antd';
import { ApiError, isMissingEndpoint, missingEndpointMessage, safeErrorMessage } from '../api/client';

export function formatError(error: unknown): string {
  if (error instanceof ApiError) {
    if (isMissingEndpoint(error)) return missingEndpointMessage(error);
    return safeErrorMessage(error.message);
  }
  return safeErrorMessage(error instanceof Error ? error.message : String(error || '未知错误'));
}

export function useFeedback() {
  const { message } = AntApp.useApp();
  return {
    error(error: unknown, action = '操作失败') {
      void message.error(`${action}：${formatError(error)}`);
    },
    success(text: string) {
      void message.success(text);
    },
    info(text: string) {
      void message.info(text);
    },
  };
}
