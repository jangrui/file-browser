import { create } from 'zustand';
import { api, safeErrorMessage } from '../api/client';
import { usePreferences } from './preferences';
import type { AuthProvider, MeResult, SystemInfo } from '../types';

type Status = 'loading' | 'anonymous' | 'authenticated' | 'error';
export type InfoStatus = 'idle' | 'loading' | 'ready' | 'error';

interface SessionState {
  status: Status;
  me: MeResult | null;
  info: SystemInfo | null;
  infoStatus: InfoStatus;
  infoError: string | null;
  providers: AuthProvider[];
  error: string | null;
  bootstrap: () => Promise<void>;
  refresh: () => Promise<void>;
  refreshInfo: () => Promise<void>;
  setAuthenticated: (me: MeResult) => void;
  setAnonymous: () => void;
}

// 系统信息请求序号，避免过期的并发响应覆盖较新的状态。
let infoSeq = 0;

function isSystemInfo(value: unknown): value is SystemInfo {
  return Boolean(value) && typeof value === 'object' && !Array.isArray(value);
}

export const useSession = create<SessionState>((set, get) => ({
  status: 'loading',
  me: null,
  info: null,
  infoStatus: 'idle',
  infoError: null,
  providers: [{ id: 'local', name: '账号密码', type: 'local', login_url: '/api/v1/auth/login' }],
  error: null,
  bootstrap: async () => {
    const seq = ++infoSeq;
    set({ status: 'loading', error: null, infoStatus: 'loading', infoError: null });
    let info: SystemInfo | null = null;
    let infoStatus: InfoStatus = 'error';
    let infoError: string | null = null;
    let providers: AuthProvider[] = get().providers;
    let sessionError: string | null = null;
    try {
      const loadedInfo = await api.systemInfo();
      if (!isSystemInfo(loadedInfo)) {
        throw new Error('系统信息格式异常');
      }
      if (seq === infoSeq) {
        info = loadedInfo;
        infoStatus = 'ready';
        usePreferences.getState().applyDefaultTheme(loadedInfo.branding?.default_theme);
        if (Array.isArray(loadedInfo.auth?.providers) && loadedInfo.auth.providers.length) {
          providers = loadedInfo.auth.providers;
        }
      }
    } catch (error) {
      if (seq === infoSeq) {
        infoError = safeErrorMessage(error instanceof Error ? error.message : String(error));
        sessionError = infoError;
      }
    }
    try {
      const providerList = await api.providers();
      providers = providerList.items || providers;
    } catch (error) {
      if (sessionError === null) sessionError = safeErrorMessage(error instanceof Error ? error.message : String(error));
    }
    const latestInfo = seq === infoSeq
      ? { info, infoStatus, infoError }
      : { info: get().info, infoStatus: get().infoStatus, infoError: get().infoError };
    try {
      const me = await api.me();
      set({ status: 'authenticated', me, ...latestInfo, providers, error: sessionError });
    } catch (error) {
      const unauthorized = error && typeof error === 'object' && 'status' in error && (error as { status?: number }).status === 401;
      if (unauthorized) {
        set({ status: 'anonymous', me: null, ...latestInfo, providers, error: sessionError });
      } else {
        set({ status: 'error', me: null, ...latestInfo, providers, error: sessionError || '无法确认登录状态' });
      }
    }
  },
  refresh: async () => {
    const me = await api.me();
    set({ me, status: 'authenticated', error: null });
  },
  refreshInfo: async () => {
    const seq = ++infoSeq;
    set({ infoStatus: 'loading', infoError: null });
    try {
      const info = await api.systemInfo();
      if (!isSystemInfo(info)) {
        throw new Error('系统信息格式异常');
      }
      if (seq !== infoSeq) return;
      usePreferences.getState().applyDefaultTheme(info.branding?.default_theme);
      set({ info, infoStatus: 'ready', infoError: null });
    } catch (error) {
      if (seq === infoSeq) {
        const infoError = safeErrorMessage(error instanceof Error ? error.message : String(error));
        set({ infoStatus: 'error', infoError });
      }
      throw error;
    }
  },
  setAuthenticated: (me) => set({ status: 'authenticated', me, error: null }),
  setAnonymous: () => set({ status: 'anonymous', me: null, error: null }),
}));

export function isAdmin(): boolean {
  return useSession.getState().me?.user?.role === 'admin';
}
