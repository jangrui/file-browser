import { create } from 'zustand';

const SHOW_HIDDEN_KEY = 'fb.showHidden';
const SIDEBAR_WIDTH_KEY = 'fb.sidebarWidth';
const SIDEBAR_COLLAPSED_KEY = 'fb.sidebarCollapsed';
const THEME_MODE_KEY = 'fb.themeMode';
// 管理员设的默认主题缓存一份，供首屏脚本使用。
const THEME_DEFAULT_KEY = 'fb.themeDefault';
const REDUCED_MOTION_KEY = 'fb.reducedMotion';
const FILES_VIEW_KEY = 'fb.filesView';
const FILES_SORT_KEY = 'fb.filesSort';
const FILES_ORDER_KEY = 'fb.filesOrder';
const FILES_PAGE_SIZE_KEY = 'fb.filesPageSize';
const MOUNT_ORDER_KEY = 'fb.mountOrder';

export type ThemeMode = 'light' | 'dark' | 'system';
export type FilesViewMode = 'list' | 'grid';
export type FilesSortField = 'name' | 'mtime' | 'size';
export type SortOrder = 'asc' | 'desc';

// 侧栏宽度范围（像素）；折叠后只保留图标栏
export const SIDEBAR_DEFAULT_WIDTH = 256;
export const SIDEBAR_MIN_WIDTH = 200;
export const SIDEBAR_MAX_WIDTH = 520;
export const SIDEBAR_COLLAPSED_WIDTH = 68;

function readItem(key: string): string | null {
  try {
    return window.localStorage.getItem(key);
  } catch {
    return null;
  }
}

function writeItem(key: string, value: string) {
  try {
    window.localStorage.setItem(key, value);
  } catch {
    // 浏览器禁用存储时仅在本次会话内生效
  }
}

function readJsonRecord(key: string): Record<string, string[]> {
  try {
    const raw = readItem(key);
    if (!raw) return {};
    const parsed = JSON.parse(raw) as unknown;
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {};
    const out: Record<string, string[]> = {};
    for (const [k, v] of Object.entries(parsed)) {
      if (Array.isArray(v)) out[k] = v.map(String);
    }
    return out;
  } catch {
    return {};
  }
}

function readThemeMode(): ThemeMode {
  const raw = readItem(THEME_MODE_KEY) || readItem(THEME_DEFAULT_KEY);
  return raw === 'light' || raw === 'dark' || raw === 'system' ? raw : 'system';
}

function readFilesView(): FilesViewMode {
  return readItem(FILES_VIEW_KEY) === 'grid' ? 'grid' : 'list';
}

function readFilesSort(): FilesSortField {
  const raw = readItem(FILES_SORT_KEY);
  return raw === 'mtime' || raw === 'size' ? raw : 'name';
}

function readFilesOrder(): SortOrder {
  return readItem(FILES_ORDER_KEY) === 'desc' ? 'desc' : 'asc';
}

function readPageSize(): number {
  const n = Number(readItem(FILES_PAGE_SIZE_KEY));
  return [20, 50, 100, 200].includes(n) ? n : 50;
}

export function clampSidebarWidth(width: number): number {
  if (!Number.isFinite(width)) return SIDEBAR_DEFAULT_WIDTH;
  return Math.round(Math.min(SIDEBAR_MAX_WIDTH, Math.max(SIDEBAR_MIN_WIDTH, width)));
}

interface PreferenceState {
  themeMode: ThemeMode;
  applyDefaultTheme: (mode: string | undefined) => void;
  setThemeMode: (mode: ThemeMode) => void;
  reducedMotion: boolean;
  setReducedMotion: (value: boolean) => void;
  showHidden: boolean;
  setShowHidden: (value: boolean) => void;
  sidebarWidth: number;
  setSidebarWidth: (width: number, persist?: boolean) => void;
  sidebarCollapsed: boolean;
  setSidebarCollapsed: (value: boolean) => void;
  filesView: FilesViewMode;
  setFilesView: (view: FilesViewMode) => void;
  filesSort: FilesSortField;
  setFilesSort: (sort: FilesSortField) => void;
  filesOrder: SortOrder;
  setFilesOrder: (order: SortOrder) => void;
  filesPageSize: number;
  setFilesPageSize: (size: number) => void;
  mountOrder: Record<string, string[]>;
  setKindMountOrder: (kind: string, orderedPaths: string[]) => void;
  resetMountOrder: () => void;
}

export const usePreferences = create<PreferenceState>((set, get) => ({
  themeMode: readThemeMode(),
  applyDefaultTheme: (mode) => {
    const fallback = mode === 'light' || mode === 'dark' ? mode : 'system';
    writeItem(THEME_DEFAULT_KEY, fallback);
    // 用户自己选过主题时不覆盖。
    if (!readItem(THEME_MODE_KEY)) set({ themeMode: fallback });
  },
  setThemeMode: (themeMode) => {
    writeItem(THEME_MODE_KEY, themeMode);
    set({ themeMode });
  },
  reducedMotion: readItem(REDUCED_MOTION_KEY) === '1',
  setReducedMotion: (reducedMotion) => {
    writeItem(REDUCED_MOTION_KEY, reducedMotion ? '1' : '0');
    set({ reducedMotion });
  },
  showHidden: readItem(SHOW_HIDDEN_KEY) === '1',
  setShowHidden: (value) => {
    writeItem(SHOW_HIDDEN_KEY, value ? '1' : '0');
    set({ showHidden: value });
  },
  sidebarWidth: clampSidebarWidth(Number(readItem(SIDEBAR_WIDTH_KEY) || SIDEBAR_DEFAULT_WIDTH)),
  setSidebarWidth: (width, persist = true) => {
    const next = clampSidebarWidth(width);
    if (persist) writeItem(SIDEBAR_WIDTH_KEY, String(next));
    set({ sidebarWidth: next });
  },
  sidebarCollapsed: readItem(SIDEBAR_COLLAPSED_KEY) === '1',
  setSidebarCollapsed: (value) => {
    writeItem(SIDEBAR_COLLAPSED_KEY, value ? '1' : '0');
    set({ sidebarCollapsed: value });
  },
  filesView: readFilesView(),
  setFilesView: (filesView) => {
    writeItem(FILES_VIEW_KEY, filesView);
    set({ filesView });
  },
  filesSort: readFilesSort(),
  setFilesSort: (filesSort) => {
    writeItem(FILES_SORT_KEY, filesSort);
    set({ filesSort });
  },
  filesOrder: readFilesOrder(),
  setFilesOrder: (filesOrder) => {
    writeItem(FILES_ORDER_KEY, filesOrder);
    set({ filesOrder });
  },
  filesPageSize: readPageSize(),
  setFilesPageSize: (filesPageSize) => {
    writeItem(FILES_PAGE_SIZE_KEY, String(filesPageSize));
    set({ filesPageSize });
  },
  mountOrder: readJsonRecord(MOUNT_ORDER_KEY),
  setKindMountOrder: (kind, orderedPaths) => {
    const next = { ...get().mountOrder, [kind]: orderedPaths };
    writeItem(MOUNT_ORDER_KEY, JSON.stringify(next));
    set({ mountOrder: next });
  },
  resetMountOrder: () => {
    writeItem(MOUNT_ORDER_KEY, '{}');
    set({ mountOrder: {} });
  },
}));
