import { create } from 'zustand';
import { api, safeErrorMessage } from '../api/client';
import { usePreferences } from './preferences';
import type { AuthProvider, MeResult, SystemInfo } from '../types';

type Status = 'loading' | 'anonymous' | 'authenticated' | 'error';

interface SessionState {
  status: Status;
  me: MeResult | null;
  info: SystemInfo | null;
  providers: AuthProvider[];
  error: string | null;
  bootstrap: () => Promise<void>;
  refresh: () => Promise<void>;
  refreshInfo: () => Promise<void>;
  setAuthenticated: (me: MeResult) => void;
  setAnonymous: () => void;
}

export const useSession = create<SessionState>((set, get) => ({
  status: 'loading',
  me: null,
  info: null,
  providers: [{ id: 'local', name: '账号密码', type: 'local', login_url: '/api/v1/auth/login' }],
  error: null,
  bootstrap: async () => {
    set({ status: 'loading', error: null });
    let info: SystemInfo | null = null;
    let providers: AuthProvider[] = get().providers;
    let infoError: string | null = null;
    try {
      info = await api.systemInfo();
      usePreferences.getState().applyDefaultTheme(info.branding?.default_theme);
      if (Array.isArray(info.auth?.providers) && info.auth.providers.length) providers = info.auth.providers;
    } catch (error) {
      infoError = safeErrorMessage(error instanceof Error ? error.message : String(error));
    }
    try {
      const providerList = await api.providers();
      providers = providerList.items || providers;
    } catch (error) {
      if (infoError === null) infoError = safeErrorMessage(error instanceof Error ? error.message : String(error));
    }
    try {
      const me = await api.me();
      set({ status: 'authenticated', me, info, providers, error: infoError });
    } catch (error) {
      const unauthorized = error && typeof error === 'object' && 'status' in error && (error as { status?: number }).status === 401;
      if (unauthorized) {
        set({ status: 'anonymous', me: null, info, providers, error: infoError });
      } else {
        set({ status: 'error', me: null, info, providers, error: infoError || '无法确认登录状态' });
      }
    }
  },
  refresh: async () => {
    const me = await api.me();
    set({ me, status: 'authenticated', error: null });
  },
  refreshInfo: async () => {
    const info = await api.systemInfo();
    usePreferences.getState().applyDefaultTheme(info.branding?.default_theme);
    set({ info });
  },
  setAuthenticated: (me) => set({ status: 'authenticated', me, error: null }),
  setAnonymous: () => set({ status: 'anonymous', me: null, error: null }),
}));

export function isAdmin(): boolean {
  return useSession.getState().me?.user?.role === 'admin';
}
