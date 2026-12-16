import type { FileInfo, MountView } from './types';

export function normalizePath(value: string): string {
  const raw = (value || '/').trim().replace(/\\/g, '/');
  const parts: string[] = [];
  for (const part of raw.split('/')) {
    if (!part || part === '.') continue;
    if (part === '..') {
      parts.pop();
      continue;
    }
    parts.push(part);
  }
  return `/${parts.join('/')}`;
}

export function joinPath(base: string, ...parts: string[]): string {
  return normalizePath([base, ...parts].filter(Boolean).join('/'));
}

export function parentPath(path: string): string {
  const clean = normalizePath(path);
  if (clean === '/') return '/';
  const parts = clean.split('/').filter(Boolean);
  parts.pop();
  return `/${parts.join('/')}`;
}

export function pathParts(path: string): Array<{ label: string; path: string }> {
  const clean = normalizePath(path);
  const items = [{ label: '全部空间', path: '/' }];
  const parts = clean.split('/').filter(Boolean);
  let current = '';
  for (const part of parts) {
    current += `/${part}`;
    items.push({ label: part, path: current });
  }
  return items;
}

export function pathMount(path: string, mounts: MountView[]): MountView | undefined {
  const clean = normalizePath(path);
  return [...mounts]
    .sort((a, b) => normalizePath(b.path).length - normalizePath(a.path).length)
    .find((mount) => clean === normalizePath(mount.path) || clean.startsWith(`${normalizePath(mount.path)}/`));
}

export function filePath(file: FileInfo, parent = '/'): string {
  return normalizePath(file.path || joinPath(parent, file.name));
}

export function formatBytes(bytes = 0): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return bytes === 0 ? '0 B' : '-';
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  const index = Math.min(Math.floor(Math.log(bytes) / Math.log(1024)), units.length - 1);
  const value = bytes / 1024 ** index;
  return `${value >= 100 || index === 0 ? value.toFixed(0) : value.toFixed(1)} ${units[index]}`;
}

export function formatDate(value?: string): string {
  if (!value) return '-';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return new Intl.DateTimeFormat('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  }).format(date);
}

export function extension(name: string): string {
  const index = name.lastIndexOf('.');
  return index >= 0 ? name.slice(index + 1).toLowerCase() : '';
}

const imageExtensions = new Set(['png', 'jpg', 'jpeg', 'bmp', 'gif', 'webp', 'avif']);
const audioExtensions = new Set(['mp3', 'wav', 'flac', 'ogg', 'm4a', 'aac']);
const videoExtensions = new Set(['mp4', 'webm', 'ogv', 'mov', 'm4v']);
const textExtensions = new Set([
  'txt', 'md', 'markdown', 'rst', 'log', 'csv', 'tsv', 'json', 'jsonl', 'yaml', 'yml', 'toml', 'ini',
  'conf', 'cfg', 'xml', 'html', 'css', 'scss', 'less', 'js', 'jsx', 'ts', 'tsx', 'vue', 'py', 'ipynb',
  'r', 'rmd', 'jl', 'go', 'rs', 'c', 'h', 'cc', 'cpp', 'hpp', 'java', 'kt', 'scala', 'sh', 'bash', 'zsh',
  'fish', 'sql', 'tex', 'bib', 'dockerfile', 'makefile', 'gitignore', 'env', 'srt', 'vtt',
]);

export function isImage(file: Pick<FileInfo, 'name' | 'mime'>): boolean {
  return Boolean(file.mime?.startsWith('image/')) || imageExtensions.has(extension(file.name));
}

export function isAudio(file: Pick<FileInfo, 'name' | 'mime'>): boolean {
  return Boolean(file.mime?.startsWith('audio/')) || audioExtensions.has(extension(file.name));
}

export function isVideo(file: Pick<FileInfo, 'name' | 'mime'>): boolean {
  return Boolean(file.mime?.startsWith('video/')) || videoExtensions.has(extension(file.name));
}

export function isText(file: Pick<FileInfo, 'name' | 'mime'>): boolean {
  const mime = file.mime || '';
  return mime.startsWith('text/') || ['application/json', 'application/xml', 'application/x-yaml'].includes(mime) ||
    textExtensions.has(extension(file.name)) || ['Dockerfile', 'Makefile', '.gitignore', '.env'].includes(file.name);
}

export function isBrowserSafeImage(file: Pick<FileInfo, 'name' | 'mime'>): boolean {
  return isImage(file) && !file.mime?.includes('svg') && extension(file.name) !== 'svg';
}

export function validateName(name: string): string | null {
  if (!name.trim()) return '名称不能为空';
  if (/^[.-]/.test(name)) return '名称不能以点或连字符开头';
  if (!/^[\p{L}\p{N}._-]+$/u.test(name)) return '名称只能包含汉字、字母、数字、点、下划线和连字符';
  return null;
}

export function fileKind(file: FileInfo): 'folder' | 'image' | 'audio' | 'video' | 'text' | 'archive' | 'file' {
  if (file.is_dir) return 'folder';
  if (isBrowserSafeImage(file)) return 'image';
  if (isAudio(file)) return 'audio';
  if (isVideo(file)) return 'video';
  if (isText(file)) return 'text';
  if (['zip', 'tar', 'gz', 'tgz', 'bz2', 'xz', '7z', 'rar'].includes(extension(file.name))) return 'archive';
  return 'file';
}

export function triggerDownload(paths: string[], base = '/api/v1/fs/download'): void {
  const search = new URLSearchParams();
  for (const path of paths) search.append('path', path);
  const link = document.createElement('a');
  link.href = `${base}?${search.toString()}`;
  link.rel = 'noopener';
  link.style.display = 'none';
  document.body.appendChild(link);
  link.click();
  link.remove();
}

export function mountKindLabel(kind: string): string {
  return {
    home: '个人空间',
    group: '用户组',
    public: '公共空间',
    dataset: '数据集',
    custom: '自定义挂载',
    share: '共享给我',
  }[kind] || kind || '其他空间';
}

export function keyOf(record: Record<string, unknown>): string {
  const candidates = ['id', 'key', 'name', 'token'];
  for (const name of candidates) {
    const value = record[name];
    if (value !== undefined && value !== null && value !== '') return String(value);
  }
  return '';
}

export function jsonText(value: unknown): string {
  if (value === undefined || value === null || value === '') return '{}';
  if (typeof value === 'string') {
    try {
      return JSON.stringify(JSON.parse(value), null, 2);
    } catch {
      return value;
    }
  }
  return JSON.stringify(value, null, 2);
}

export function relativeSegments(file: File): string[] {
  const raw = (file as File & { webkitRelativePath?: string }).webkitRelativePath || file.name;
  return raw.replace(/\\/g, '/').split('/').filter(Boolean);
}

export function safeText(value: unknown): string {
  if (value === null || value === undefined) return '-';
  if (typeof value === 'string') return value;
  if (typeof value === 'number' || typeof value === 'boolean') return String(value);
  return JSON.stringify(value);
}
