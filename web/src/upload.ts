import * as tus from 'tus-js-client';
import { ApiError, api, safeErrorMessage } from './api/client';
import { useSession } from './store/session';
import { useTransfers } from './store/transfers';
import type { TransferRecord } from './types';
import { joinPath } from './utils';

export interface UploadCandidate {
  file: File;
  relativePath: string[];
}

interface UploadCallbacks {
  onSuccess?: () => void;
}

interface UploadControl {
  upload: tus.Upload;
  callbacks: UploadCallbacks;
  phase: 'pending' | 'active' | 'publishing' | 'paused' | 'error' | 'success' | 'cancelled';
  prepared: boolean;
  preparing: boolean;
  slotHeld: boolean;
  awaitingPublication?: boolean;
  retryPublication?: boolean;
}

interface PublicationStatus {
  published: boolean;
  publication_status?: 'uploading' | 'pending' | 'publishing' | 'published' | 'failed';
  publication_error?: string;
  content_sha256?: string;
}

const controls = new Map<string, UploadControl>();
const pendingQueue: string[] = [];
const maxActiveUploads = 3;
let activeUploads = 0;
let uploadSequence = 0;

function uploadStorageKey(userId: string | number): string {
  return `file-browser:uploads:${userId}`;
}

function storedUploads(userId: string | number): TransferRecord[] {
  try {
    const records: TransferRecord[] = JSON.parse(sessionStorage.getItem(uploadStorageKey(userId)) || '[]');
    return records.filter((record) => record.kind === 'upload' && record.targetPath && record.originalFile);
  } catch {
    return [];
  }
}

function rememberUpload(id: string, record?: TransferRecord): void {
  const userId = useSession.getState().me?.user?.id;
  if (userId == null) return;
  try {
    const records = storedUploads(userId).filter((item) => item.id !== id);
    if (record) records.unshift(record);
    sessionStorage.setItem(uploadStorageKey(userId), JSON.stringify(records.slice(0, 80)));
  } catch {
    // 浏览器禁用会话存储时，当前页面仍可上传。
  }
}

useSession.subscribe((session, previous) => {
  const userId = session.me?.user?.id;
  if (userId === previous.me?.user?.id) return;
  pendingQueue.length = 0;
  for (const control of controls.values()) {
    control.phase = 'cancelled';
    void control.upload.abort(false).catch(() => undefined);
  }
  controls.clear();
  activeUploads = 0;
  useTransfers.getState().restoreUploads(userId == null ? [] : storedUploads(userId).map((item) => {
    if (item.status === 'success') return item;
    return {
      ...item, status: 'paused', stage: undefined,
      message: `${item.message || '上传中断'} · 重新选择原文件以继续`,
    };
  }));
});

function saveUpload(id: string, patch: Partial<TransferRecord> = {}): void {
  const item = useTransfers.getState().items.find((entry) => entry.id === id);
  if (item) rememberUpload(id, { ...item, ...patch });
}

// 429 在这一层按 Retry-After 原样重发：若交给 tus 处理，续传探测（HEAD）收到任何 4xx
// 都会丢弃原上传并从零新建，大文件会反复重传而无法完成。
function credentialsHttpStack(onThrottle: (seconds: number) => void): tus.HttpStack {
  const base = new tus.DefaultHttpStack({});
  return {
    getName: () => 'FileBrowserCredentialsHttpStack',
    createRequest(method: string, url: string): tus.HttpRequest {
      const headers = new Map<string, string>();
      let onProgress: ((bytesSent: number) => void) | undefined;
      let current = base.createRequest(method, url);
      let timer: number | undefined;
      let aborted = false;
      return {
        getMethod: () => method,
        getURL: () => url,
        setHeader: (name, value) => { headers.set(name, value); },
        getHeader: (name) => headers.get(name),
        setProgressHandler: (handler) => { onProgress = handler; },
        getUnderlyingObject: () => current.getUnderlyingObject(),
        abort: () => {
          aborted = true;
          window.clearTimeout(timer);
          return current.abort();
        },
        send: async (body: unknown) => {
          // 每次只校验当前分片，避免把整个文件读入浏览器内存。
          if (method === 'PATCH' && body instanceof Blob && window.crypto?.subtle) {
            const digest = new Uint8Array(await window.crypto.subtle.digest('SHA-256', await body.arrayBuffer()));
            headers.set('Upload-Checksum', `sha256 ${btoa(String.fromCharCode(...digest))}`);
          }
          for (;;) {
            // 校验和计算或限流等待期间可能已暂停或取消；与中止的 XHR 一样不再回应。
            if (aborted) return new Promise<tus.HttpResponse>(() => {});
            current = base.createRequest(method, url);
            const underlying = current.getUnderlyingObject?.();
            if (underlying instanceof XMLHttpRequest) underlying.withCredentials = true;
            headers.forEach((value, name) => current.setHeader(name, value));
            if (onProgress) current.setProgressHandler(onProgress);
            const response = await current.send(body);
            if (response.getStatus() !== 429) return response;
            const seconds = Math.max(1, Number(response.getHeader('Retry-After')) || 5);
            onThrottle(seconds);
            // 暂停或取消会清掉定时器，这个请求随之废弃。
            await new Promise((resolve) => { timer = window.setTimeout(resolve, seconds * 1000); });
          }
        },
      };
    },
  };
}

function candidateId(candidate: UploadCandidate, target: string): string {
  uploadSequence += 1;
  return `upload-${Date.now()}-${uploadSequence}-${target}-${candidate.file.size}`;
}

async function ensureDirectories(currentPath: string, candidates: UploadCandidate[]): Promise<void> {
  const directories = new Set<string>();
  for (const candidate of candidates) {
    const dirs = candidate.relativePath.slice(0, -1);
    let path = currentPath;
    for (const dir of dirs) {
      path = joinPath(path, dir);
      directories.add(path);
    }
  }
  const ordered = [...directories].sort((a, b) => a.split('/').length - b.split('/').length);
  for (const path of ordered) {
    try {
      await api.mkdir(path);
    } catch (error) {
      if (error instanceof ApiError && error.code === 'already_exists') continue;
      throw new Error(`创建目录 ${path} 失败：${safeErrorMessage(error instanceof Error ? error.message : String(error))}`);
    }
  }
}

function queueUpload(id: string): void {
  if (!pendingQueue.includes(id)) pendingQueue.push(id);
}

function removeQueuedUpload(id: string): void {
  const index = pendingQueue.indexOf(id);
  if (index >= 0) pendingQueue.splice(index, 1);
}

function releaseSlot(control: UploadControl): void {
  if (!control.slotHeld) return;
  control.slotHeld = false;
  activeUploads = Math.max(0, activeUploads - 1);
  pumpQueue();
}

function publicationEndpoint(control: UploadControl): string {
  if (!control.upload.url) throw new Error('上传记录已失效，请重新选择文件');
  const url = new URL(control.upload.url, window.location.origin);
  if (url.origin !== window.location.origin || !/^\/api\/v1\/tus\/[^/]+$/.test(url.pathname)) {
    throw new Error('上传记录地址无效，请重新选择文件');
  }
  return url.pathname.slice('/api/v1'.length);
}

async function finishPublication(control: UploadControl, id: string, retry = false): Promise<void> {
  const store = useTransfers.getState();
  control.phase = 'publishing';
  control.awaitingPublication = true;
  store.update(id, { status: 'running', stage: 'publishing', progress: 100, message: '正在校验并保存…' });
  releaseSlot(control);
  try {
    const endpoint = publicationEndpoint(control);
    if (retry && control.retryPublication) {
      await api.raw(`${endpoint}/publish`, { method: 'POST' });
      control.retryPublication = false;
    }
    let consecutiveErrors = 0;
    while (control.phase === 'publishing') {
      let status: PublicationStatus;
      try {
        status = await api.raw<PublicationStatus>(endpoint);
        consecutiveErrors = 0;
      } catch (reason) {
        if (reason instanceof ApiError && reason.status === 429) {
          store.update(id, { message: '请求过于频繁，稍后自动确认保存结果…' });
          await new Promise((resolve) => window.setTimeout(resolve, 5000));
          continue;
        }
        consecutiveErrors += 1;
        if (!(reason instanceof ApiError) || ![0, 502, 503, 504].includes(reason.status) || consecutiveErrors >= 5) throw reason;
        store.update(id, { message: '连接中断，正在重新确认保存结果…' });
        await new Promise((resolve) => window.setTimeout(resolve, 1500));
        continue;
      }
      if (status.published || status.publication_status === 'published') {
        if (control.phase !== 'publishing') return;
        control.awaitingPublication = false;
        control.phase = 'success';
        store.update(id, { status: 'success', stage: undefined, progress: 100, message: '上传完成', sha256: status.content_sha256 });
        saveUpload(id);
        // 只有确认文件发布成功，才移除续传记录；页面重载后仍能找回待发布上传。
        void control.upload.findPreviousUploads().then((previous) => Promise.all(
          previous.filter((item) => item.uploadUrl === control.upload.url)
            .map((item) => tus.defaultOptions.urlStorage.removeUpload(item.urlStorageKey)),
        )).catch(() => undefined);
        controls.delete(id);
        control.callbacks.onSuccess?.();
        return;
      }
      if (status.publication_status === 'failed') {
        control.retryPublication = true;
        throw new Error(status.publication_error || '文件保存失败，请点击继续重试');
      }
      await new Promise((resolve) => window.setTimeout(resolve, 1000));
    }
  } catch (reason) {
    if (control.phase !== 'publishing') return;
    control.phase = 'error';
    store.update(id, { status: 'error', message: safeErrorMessage(reason instanceof Error ? reason.message : String(reason)) });
  }
}

function startUpload(control: UploadControl, id: string): void {
  if (control.prepared) {
    control.upload.start();
    return;
  }
  if (control.preparing) return;

  control.preparing = true;
  void control.upload.findPreviousUploads()
    .then((previousUploads) => {
      control.preparing = false;
      control.prepared = true;
      if (control.phase !== 'active') return;
      if (previousUploads.length) {
        control.upload.resumeFromPreviousUpload(previousUploads[0]);
        useTransfers.getState().update(id, { message: '从上次断点继续' });
      }
      control.upload.start();
    })
    .catch(() => {
      control.preparing = false;
      control.prepared = true;
      if (control.phase === 'active') control.upload.start();
    });
}

function activateUpload(control: UploadControl, id: string): void {
  control.phase = 'active';
  control.slotHeld = true;
  activeUploads += 1;
  useTransfers.getState().update(id, {
    status: 'running',
    message: control.prepared ? '正在续传' : '检查断点…',
  });
  startUpload(control, id);
}

function pumpQueue(): void {
  while (activeUploads < maxActiveUploads) {
    const index = pendingQueue.findIndex((id) => {
      const control = controls.get(id);
      return control?.phase === 'pending' && !control.slotHeld;
    });
    if (index < 0) return;
    const [id] = pendingQueue.splice(index, 1);
    const control = controls.get(id);
    if (!control || control.phase !== 'pending' || control.slotHeld) continue;
    activateUpload(control, id);
  }
}

function registerCandidate(
  candidate: UploadCandidate,
  currentPath: string,
  chunkSize: number,
  callbacks: UploadCallbacks,
  restored?: TransferRecord,
): string {
  const target = restored?.targetPath ?? joinPath(currentPath, ...candidate.relativePath);
  const id = restored?.id ?? candidateId(candidate, target);
  const { name, type, lastModified } = candidate.file;
  const userId = useSession.getState().me?.user?.id;
  const store = useTransfers.getState();
  if (restored) {
    store.update(id, { status: 'pending', message: '等待检查上次断点' });
  } else {
    store.add({
      id,
      label: candidate.relativePath.join('/'),
      kind: 'upload',
      status: 'pending',
      progress: 0,
      size: candidate.file.size,
      uploaded: 0,
      message: '等待上传',
      targetPath: target,
      originalFile: { name, type, lastModified },
    });
    saveUpload(id);
  }

  const control = {
    phase: 'pending',
    prepared: false,
    preparing: false,
    slotHeld: false,
  } as UploadControl;
  const uploadOptions: NonNullable<ConstructorParameters<typeof tus.Upload>[1]> = {
    endpoint: '/api/v1/tus',
    chunkSize: Math.max(1, chunkSize),
    retryDelays: [0, 1000, 3000, 5000, 10000],
    fingerprint: async (file) => JSON.stringify({
      origin: window.location.origin,
      userId: String(userId ?? ''),
      path: target,
      name: file.name,
      size: file.size,
      type: file.type,
      lastModified: file.lastModified,
    }),
    metadata: {
      path: target,
      filename: candidate.file.name,
      filetype: candidate.file.type || 'application/octet-stream',
    },
    headers: {
      'X-Requested-With': 'XMLHttpRequest',
    },
    httpStack: credentialsHttpStack((seconds) => {
      if (control.phase === 'active') store.update(id, { message: `请求过于频繁，${seconds} 秒后自动继续` });
    }),
    removeFingerprintOnSuccess: false,
    storeFingerprintForResuming: true,
    onProgress: (bytesSent, bytesTotal) => {
      if (control.phase !== 'active') return;
      const total = bytesTotal || candidate.file.size;
      const progress = total > 0 ? Math.min(100, Math.round((bytesSent / total) * 100)) : 0;
      store.update(id, {
        status: 'running',
        uploaded: bytesSent,
        size: total,
        progress,
        message: progress >= 100 ? '正在完成' : `${progress}%`,
      });
    },
    onChunkComplete: (_chunkSize, bytesAccepted, bytesTotal) => {
      if (control.phase !== 'active') return;
      const progress = bytesTotal > 0 ? Math.floor(100 * bytesAccepted / bytesTotal) : 0;
      saveUpload(id, { status: 'running', uploaded: bytesAccepted, progress, message: `已上传 ${progress}%` });
    },
    onError: (error) => {
      if (control.phase !== 'active') return;
      control.phase = 'error';
      store.update(id, {
        status: 'error',
        message: safeErrorMessage(error.message || '上传失败'),
      });
      releaseSlot(control);
    },
    onSuccess: () => {
      if (control.phase !== 'active') return;
      store.update(id, { uploaded: candidate.file.size, size: candidate.file.size });
      saveUpload(id, { progress: 100, message: '等待确认文件是否已保存' });
      void finishPublication(control, id);
    },
  };

  const upload = new tus.Upload(candidate.file, uploadOptions);
  control.upload = upload;
  control.callbacks = callbacks;
  controls.set(id, control);
  queueUpload(id);
  return id;
}

export function reselectUpload(id: string, file: File): void {
  const record = useTransfers.getState().items.find((item) => item.id === id);
  if (!record?.targetPath || !record.originalFile || record.status !== 'paused' || controls.has(id)) return;
  const original = record.originalFile;
  if (file.name !== original.name || file.size !== record.size || file.type !== original.type || file.lastModified !== original.lastModified) {
    throw new Error('所选文件与原文件不匹配，请选择原文件');
  }
  const chunkSize = Number(useSession.getState().info?.upload?.chunk_size || 8 * 1024 * 1024);
  registerCandidate({ file, relativePath: [] }, '', Number.isFinite(chunkSize) ? chunkSize : 8 * 1024 * 1024, {}, record);
  pumpQueue();
}

export function needsUploadFile(item: TransferRecord): boolean {
  return item.kind === 'upload' && item.status === 'paused' && !controls.has(item.id);
}

export function forgetUpload(id: string): void {
  rememberUpload(id);
  useTransfers.getState().remove(id);
}

export async function uploadCandidates(
  candidates: UploadCandidate[],
  currentPath: string,
  chunkSize: number,
  callbacks: UploadCallbacks = {},
): Promise<string[]> {
  if (!candidates.length) return [];
  if (!tus.isSupported) throw new Error('当前浏览器不支持 TUS 分片上传');
  const userId = useSession.getState().me?.user?.id;
  await ensureDirectories(currentPath, candidates);
  if (userId == null || useSession.getState().me?.user?.id !== userId) throw new Error('登录状态已变化，请重新选择文件');
  const ids = candidates.map((candidate) => registerCandidate(candidate, currentPath, chunkSize, callbacks));
  pumpQueue();
  return ids;
}

export function pauseUpload(id: string): void {
  const control = controls.get(id);
  if (!control) return;
  if (control.phase === 'pending') {
    control.phase = 'paused';
    removeQueuedUpload(id);
    useTransfers.getState().update(id, { status: 'paused', message: '已暂停，等待继续上传' });
    return;
  }
  if (control.phase !== 'active') return;
  control.phase = 'paused';
  useTransfers.getState().update(id, { status: 'paused', message: '已暂停，可继续续传' });
  void control.upload.abort(false)
    .catch(() => undefined)
    .finally(() => releaseSlot(control));
}

export function resumeUpload(id: string): void {
  const control = controls.get(id);
  if (!control || !['paused', 'error'].includes(control.phase)) return;
  if (control.awaitingPublication) {
    void finishPublication(control, id, true);
    return;
  }
  control.phase = 'pending';
  useTransfers.getState().update(id, { status: 'pending', message: '等待上传' });
  queueUpload(id);
  pumpQueue();
}

export function cancelUpload(id: string): void {
  const control = controls.get(id);
  if (!control || ['success', 'cancelled'].includes(control.phase)) return;
  if (control.awaitingPublication) return;
  const wasActive = control.phase === 'active';
  control.phase = 'cancelled';
  rememberUpload(id);
  removeQueuedUpload(id);
  useTransfers.getState().update(id, {
    status: 'cancelled',
    message: wasActive ? '已取消并终止服务端上传' : '已取消',
  });
  if (!wasActive) return;
  void control.upload.abort(true)
    .catch(() => undefined)
    .finally(() => releaseSlot(control));
}
