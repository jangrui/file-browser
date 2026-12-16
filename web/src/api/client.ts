import type { ApiErrorShape, JsonRecord } from '../types';

const API_BASE = '/api/v1';

export class ApiError extends Error {
  status: number;
  code: string;
  details?: unknown;

  constructor(status: number, payload: Partial<ApiErrorShape>, fallback: string) {
    super(payload.message || fallback || `请求失败（HTTP ${status}）`);
    this.name = 'ApiError';
    this.status = status;
    this.code = payload.code || 'request_failed';
    this.details = payload.details;
  }
}

export function apiMessage(error: unknown): string {
  if (error instanceof Error) return error.message;
  return String(error || '未知错误');
}

export function safeErrorMessage(message: string): string {
  return message
    .replace(/\b(?:GET|POST|PUT|PATCH|DELETE)\s+\/api\/v1(?:\/[^\s，。；;]*)?/gi, '当前功能')
    .replace(/\/api\/v1(?:\/[^\s，。；;]*)?/gi, '当前功能')
    .replace(/\s*（(?:[a-z]+_)+[a-z]+）/gi, '')
    .trim();
}

export function isMissingEndpoint(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 404 || error.status === 405 || error.status === 501);
}

export function missingEndpointMessage(_error: unknown): string {
  return '当前功能暂不可用，请稍后重试或联系管理员';
}

export function expectList<T>(value: unknown, _resource?: string): import('../types').ListResult<T> {
  if (!value || typeof value !== 'object') {
    throw new ApiError(200, { code: 'invalid_list' }, '返回的数据格式异常，请稍后重试');
  }
  const candidate = value as { items?: unknown; total?: unknown };
  if (!Array.isArray(candidate.items) || typeof candidate.total !== 'number') {
    throw new ApiError(200, { code: 'invalid_list' }, '返回的列表数据不完整，请稍后重试');
  }
  return { items: candidate.items as T[], total: candidate.total };
}

function queryString(params?: Record<string, unknown>): string {
  if (!params) return '';
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value === undefined || value === null || value === '') continue;
    if (Array.isArray(value)) {
      for (const item of value) {
        if (item !== undefined && item !== null && item !== '') search.append(key, String(item));
      }
    } else {
      search.set(key, String(value));
    }
  }
  const text = search.toString();
  return text ? `?${text}` : '';
}

export interface RequestOptions {
  method?: string;
  query?: Record<string, unknown>;
  body?: BodyInit | JsonRecord | JsonRecord[] | null;
  headers?: Record<string, string>;
  signal?: AbortSignal;
  raw?: boolean;
}

async function parseResponse<T>(response: Response): Promise<T> {
  if (response.status === 204) return undefined as T;
  const contentType = response.headers.get('content-type') || '';
  const text = await response.text();
  if (!response.ok) {
    let payload: Partial<ApiErrorShape> = {};
    try {
      const parsed = JSON.parse(text) as { error?: Partial<ApiErrorShape>; message?: string };
      payload = parsed.error || { message: parsed.message };
    } catch {
      if (text) payload = { message: text.slice(0, 300) };
    }
    const fallback = response.status === 404 ? '当前功能暂不可用' : `请求失败（HTTP ${response.status}）`;
    throw new ApiError(response.status, payload, fallback);
  }
  if (!text) return undefined as T;
  if (contentType.includes('application/json') || /^[\s]*[{[]/.test(text)) {
    try {
      return JSON.parse(text) as T;
    } catch {
      throw new ApiError(response.status, { code: 'invalid_json' }, '服务返回的数据无法解析');
    }
  }
  return text as unknown as T;
}

export async function request<T>(endpoint: string, options: RequestOptions = {}): Promise<T> {
  const method = options.method || 'GET';
  const headers: Record<string, string> = {
    'X-Requested-With': 'XMLHttpRequest',
    ...options.headers,
  };
  let body: BodyInit | undefined;
  if (options.body instanceof FormData || options.body instanceof Blob || typeof options.body === 'string') {
    body = options.body;
  } else if (options.body !== undefined && options.body !== null) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(options.body);
  }
  if (typeof body === 'string' && !headers['Content-Type']) headers['Content-Type'] = 'text/plain;charset=UTF-8';
  let response: Response;
  try {
    response = await fetch(`${API_BASE}${endpoint}${queryString(options.query)}`, {
      method,
      credentials: 'include',
      headers,
      body,
      signal: options.signal,
    });
  } catch (error) {
    if (error instanceof DOMException && error.name === 'AbortError') throw error;
    throw new ApiError(0, { code: 'network_error' }, '无法连接服务，请检查网络后重试');
  }
  return parseResponse<T>(response);
}

export function absoluteUrl(endpoint: string, query?: Record<string, unknown>): string {
  return `${API_BASE}${endpoint}${queryString(query)}`;
}

export function downloadUrl(paths: string[], inline = false): string {
  return absoluteUrl('/fs/download', { path: paths, inline: inline ? 1 : 0 });
}

export const api = {
  login: (body: { username: string; password: string; otp?: string }) =>
    request<{ token?: string; user?: unknown; expires_at?: string }>('/auth/login', { method: 'POST', body }),
  logout: () => request<void>('/auth/logout', { method: 'POST' }),
  me: () => request<import('../types').MeResult>('/auth/me'),
  providers: () => request<import('../types').ListResult<import('../types').AuthProvider>>('/auth/providers'),
  changePassword: (body: { old_password: string; new_password: string }) =>
    request<void>('/auth/password', { method: 'PUT', body }),
  systemInfo: () => request<import('../types').SystemInfo>('/system/info'),
  mounts: () => request<import('../types').ListResult<import('../types').MountView>>('/fs/mounts'),
  list: (query: { path: string; sort?: string; order?: string; page?: number; page_size?: number; show_hidden?: 1 }) =>
    request<import('../types').ListResult<import('../types').FileInfo>>('/fs/list', { query }),
  stat: (path: string) => request<import('../types').FileInfo>('/fs/stat', { query: { path } }),
  tree: (path: string, showHidden = false) =>
    request<import('../types').ListResult<import('../types').FileInfo>>('/fs/tree', { query: { path, show_hidden: showHidden ? 1 : undefined } }),
  readContent: (path: string, etag?: string) =>
    request<import('../types').ContentResult>('/fs/content', {
      query: { path },
      headers: etag ? { 'If-None-Match': etag } : undefined,
    }),
  saveContent: (path: string, content: string, etag: string) =>
    request<import('../types').ContentSaveResult>('/fs/content', {
      method: 'PUT',
      query: { path },
      body: { content },
      headers: { 'If-Match': etag },
    }),
  mkdir: (path: string) => request<import('../types').FileInfo>('/fs/mkdir', { method: 'POST', body: { path } }),
  touch: (path: string) => request<import('../types').FileInfo>('/fs/touch', { method: 'POST', body: { path } }),
  rename: (path: string, newName: string) =>
    request<import('../types').FileInfo>('/fs/rename', { method: 'POST', body: { path, new_name: newName } }),
  chown: (paths: string[], recursive = false) =>
    request<void>('/fs/chown', { method: 'POST', body: { paths, recursive } }),
  createTask: (body: { type: string; sources: string[]; dest?: string; options?: Record<string, unknown> }) =>
    request<import('../types').TaskRecord>('/tasks', { method: 'POST', body }),
  tasks: () => request<import('../types').ListResult<import('../types').TaskRecord>>('/tasks'),
  task: (id: string) => request<import('../types').TaskRecord>(`/tasks/${encodeURIComponent(id)}`),
  cancelTask: (id: string) => request<void>(`/tasks/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  search: (query: { path?: string; q: string; limit?: number; show_hidden?: 1 }) =>
    request<import('../types').ListResult<import('../types').SearchResult> & { truncated: boolean }>('/search', { query }),
  // 最近路径按挂载点记录，后端要求 mount 参数
  history: (mount: string) =>
    request<import('../types').ListResult<import('../types').HistoryEntry>>('/path-history', { query: { mount } }),
  addHistory: (path: string, mount: string) =>
    request<unknown>('/path-history', { method: 'POST', query: { mount }, body: { path } }),
  clearHistory: (mount: string) => request<void>('/path-history', { method: 'DELETE', query: { mount } }),
  shares: (query?: Record<string, unknown>) =>
    request<import('../types').ListResult<import('../types').ShareRecord>>('/shares', { query }),
  createShare: (body: JsonRecord) => request<import('../types').ShareRecord>('/shares', { method: 'POST', body }),
  updateShare: (id: string, body: JsonRecord) =>
    request<import('../types').ShareRecord>(`/shares/${encodeURIComponent(id)}`, { method: 'PUT', body }),
  deleteShare: (id: string) => request<void>(`/shares/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  internalShare: (body: JsonRecord) => request<unknown>('/shares/internal', { method: 'POST', body }),
  internalShares: (query?: Record<string, unknown>) =>
    request<import('../types').ListResult<JsonRecord>>('/shares/internal', { query }),
  unshare: (id: string | number) =>
    request<void>(`/shares/internal/${encodeURIComponent(String(id))}`, { method: 'DELETE' }),
  trash: (query?: Record<string, unknown>) =>
    request<import('../types').ListResult<JsonRecord>>('/trash', { query }),
  restoreTrash: (ids: Array<string | number>, dest?: string) =>
    request<void>('/trash/restore', { method: 'POST', body: dest ? { ids, dest } : { ids } }),
  deleteTrash: (ids: Array<string | number>) => request<void>('/trash', { method: 'DELETE', body: { ids } }),
  clearTrash: () => request<void>('/trash/all', { method: 'DELETE' }),
  quota: () => request<JsonRecord>('/quota'),
  adminQuota: () => request<JsonRecord>('/admin/quota'),
  rescanQuota: () => request<unknown>('/admin/quota/rescan', { method: 'POST' }),
  apiKeys: () => request<import('../types').ListResult<JsonRecord>>('/apikeys'),
  createApiKey: (body: JsonRecord) => request<JsonRecord>('/apikeys', { method: 'POST', body }),
  deleteApiKey: (id: string) => request<void>(`/apikeys/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  sshKeys: () => request<import('../types').ListResult<JsonRecord>>('/sftp/keys'),
  createSshKey: (body: JsonRecord) => request<JsonRecord>('/sftp/keys', { method: 'POST', body }),
  updateSshKey: (id: string, body: JsonRecord) =>
    request<JsonRecord>(`/sftp/keys/${encodeURIComponent(id)}`, { method: 'PUT', body }),
  deleteSshKey: (id: string) => request<void>(`/sftp/keys/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  mfaStatus: () => request<JsonRecord>('/auth/mfa'),
  mfaSetup: (body?: JsonRecord) => request<JsonRecord>('/auth/mfa/setup', { method: 'POST', body }),
  mfaEnable: (body: JsonRecord) => request<JsonRecord>('/auth/mfa/enable', { method: 'POST', body }),
  mfaDisable: (body: JsonRecord) => request<void>('/auth/mfa/disable', { method: 'POST', body }),
  mfaRecoveryCodes: (body?: JsonRecord) =>
    request<import('../types').ListResult<string>>('/auth/mfa/recovery-codes', { method: 'POST', body }),
  wopiOpen: (path: string) => request<JsonRecord>('/wopi/open', { query: { path } }),
  adminList: <T>(resource: string, query?: Record<string, unknown>) =>
    request<import('../types').ListResult<T>>(`/admin/${resource}`, { query }),
  adminGet: <T>(resource: string, id: string | number) => request<T>(`/admin/${resource}/${encodeURIComponent(String(id))}`),
  adminCreate: <T>(resource: string, body: JsonRecord) =>
    request<T>(`/admin/${resource}`, { method: 'POST', body }),
  adminUpdate: <T>(resource: string, id: string | number, body: JsonRecord) =>
    request<T>(`/admin/${resource}/${encodeURIComponent(String(id))}`, { method: 'PUT', body }),
  adminDelete: (resource: string, id: string | number) =>
    request<void>(`/admin/${resource}/${encodeURIComponent(String(id))}`, { method: 'DELETE' }),
  adminAction: <T>(resource: string, id: string | number, action: string, body?: JsonRecord) =>
    request<T>(`/admin/${resource}/${encodeURIComponent(String(id))}/${action}`, { method: 'POST', body }),
  raw: <T>(endpoint: string, options?: RequestOptions) => request<T>(endpoint, options),
};
