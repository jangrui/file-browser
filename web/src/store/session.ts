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

// 分别跟踪系统信息、登录态与登录方式列表序号，避免过期的异步响应在提交时覆盖较新的状态。
let infoSeq = 0;
let sessionSeq = 0;
let providersSeq = 0;

function isSystemInfo(value: unknown): value is SystemInfo {
  return Boolean(value) && typeof value === 'object' && !Array.isArray(value);
}

export const useSession = create<SessionState>((set) => ({
  status: 'loading',
  me: null,
  info: null,
  infoStatus: 'idle',
  infoError: null,
  providers: [{ id: 'local', name: '账号密码', type: 'local', login_url: '/api/v1/auth/login' }],
  error: null,
  bootstrap: async () => {
    const seq = ++infoSeq;
    const authSeq = ++sessionSeq;
    const pSeq = ++providersSeq;
    set({ status: 'loading', error: null, infoStatus: 'loading', infoError: null });
    let info: SystemInfo | null = null;
    let infoStatus: InfoStatus = 'error';
    let infoError: string | null = null;
    let infoProviders: AuthProvider[] | null = null;
    let fetchedProviders: AuthProvider[] | null = null;
    let providerError: string | null = null;
    try {
      const loadedInfo = await api.systemInfo();
      if (!isSystemInfo(loadedInfo)) {
        throw new Error('系统信息格式异常');
      }
      if (seq === infoSeq) {
        info = loadedInfo;
        infoStatus = 'ready';
        if (Array.isArray(loadedInfo.auth?.providers) && loadedInfo.auth.providers.length) {
          infoProviders = loadedInfo.auth.providers;
        }
      }
    } catch (error) {
      if (seq === infoSeq) {
        infoError = safeErrorMessage(error instanceof Error ? error.message : String(error));
      }
    }
    try {
      const providerList = await api.providers();
      if (!providerList || typeof providerList !== 'object' || Array.isArray(providerList) || !Array.isArray(providerList.items)) {
        throw new Error('登录方式列表格式异常');
      }
      if (pSeq === providersSeq) {
        fetchedProviders = providerList.items;
      }
    } catch (error) {
      if (pSeq === providersSeq) {
        providerError = safeErrorMessage(error instanceof Error ? error.message : String(error));
      }
    }
    const commit = (
      nextStatus: Status,
      me: MeResult | null,
      fallbackError: string | null = null,
    ) => {
      let themeToApply: { shouldApply: boolean; mode?: string } = { shouldApply: false };
      // 在真正提交状态时重新核对序号，避免等待 /auth/me 期间的状态变更被旧结果覆盖。
      set((state) => {
        const next: Partial<SessionState> = {};
        if (seq === infoSeq) {
          next.info = info;
          next.infoStatus = infoStatus;
          next.infoError = infoError;
          if (infoStatus === 'ready' && info) {
            themeToApply = { shouldApply: true, mode: info.branding?.default_theme };
          }
        }
        if (pSeq === providersSeq) {
          if (fetchedProviders !== null) {
            next.providers = fetchedProviders;
          } else if (seq === infoSeq && infoProviders !== null) {
            next.providers = infoProviders;
          }
        }
        if (authSeq === sessionSeq) {
          const sessionError = (seq === infoSeq ? infoError : null) || providerError;
          next.status = nextStatus;
          next.me = me;
          next.error = sessionError || fallbackError;
        }
        return Object.keys(next).length ? next : state;
      });
      if (themeToApply.shouldApply && seq === infoSeq) {
        usePreferences.getState().applyDefaultTheme(themeToApply.mode);
      }
    };
    try {
      const me = await api.me();
      commit('authenticated', me);
    } catch (error) {
      const unauthorized = error && typeof error === 'object' && 'status' in error && (error as { status?: number }).status === 401;
      if (unauthorized) {
        commit('anonymous', null);
      } else {
        commit('error', null, '无法确认登录状态');
      }
    }
  },
  refresh: async () => {
    const authSeq = ++sessionSeq;
    try {
      const me = await api.me();
      if (authSeq !== sessionSeq) return;
      set({ me, status: 'authenticated', error: null });
    } catch (error) {
      if (authSeq === sessionSeq) {
        const unauthorized = error && typeof error === 'object' && 'status' in error && (error as { status?: number }).status === 401;
        set((state) => {
          if (state.status !== 'loading') return state;
          return unauthorized
            ? { status: 'anonymous', me: null, error: null }
            : { status: 'error', me: null, error: '无法确认登录状态' };
        });
      }
      throw error;
    }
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
      set({ info, infoStatus: 'ready', infoError: null });
      if (seq === infoSeq) {
        usePreferences.getState().applyDefaultTheme(info.branding?.default_theme);
      }
    } catch (error) {
      if (seq === infoSeq) {
        const infoError = safeErrorMessage(error instanceof Error ? error.message : String(error));
        set({ infoStatus: 'error', infoError });
      }
      throw error;
    }
  },
  setAuthenticated: (me) => {
    sessionSeq += 1;
    set({ status: 'authenticated', me, error: null });
  },
  setAnonymous: () => {
    sessionSeq += 1;
    set({ status: 'anonymous', me: null, error: null });
  },
}));

export function isAdmin(): boolean {
  return useSession.getState().me?.user?.role === 'admin';
}
