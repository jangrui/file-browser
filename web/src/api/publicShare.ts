import { ApiError, request } from './client';
import type { FileInfo, ListResult, ShareInfo } from '../types';

const base = (token: string, action: string) => `/s/${encodeURIComponent(token)}/${action}`;

export const publicShareApi = {
  info: (token: string) => request<ShareInfo>(base(token, 'info')),
  auth: (token: string, body: { password?: string; email?: string; code?: string }) =>
    request<unknown>(base(token, 'auth'), { method: 'POST', body }),
  otp: (token: string, body: { email: string; password?: string }) =>
    request<{ email?: string; expires_at?: string; resend_at?: string }>(base(token, 'otp'), { method: 'POST', body }),
  list: (token: string, query: { path?: string; page?: number; page_size?: number }) =>
    request<ListResult<FileInfo>>(base(token, 'list'), { query }),
  download: (token: string, paths: string[]) =>
    `/api/v1/s/${encodeURIComponent(token)}/download?${paths
      .map((path) => `path=${encodeURIComponent(path)}`)
      .join('&')}`,
  uploadUrl: (token: string, path: string) =>
    `/api/v1/s/${encodeURIComponent(token)}/upload?path=${encodeURIComponent(path)}`,
};

export function shareNeedsPassword(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 401 || error.status === 403);
}
