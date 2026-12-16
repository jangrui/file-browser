import { create } from 'zustand';
import { api, safeErrorMessage } from '../api/client';
import type { MountView } from '../types';
import { normalizePath } from '../utils';

interface MountState {
  mounts: MountView[];
  loading: boolean;
  error: string | null;
  loaded: boolean;
  load: (force?: boolean) => Promise<void>;
  reset: () => void;
}

export const useMounts = create<MountState>((set, get) => ({
  mounts: [],
  loading: false,
  error: null,
  loaded: false,
  load: async (force = false) => {
    if (get().loading || (get().loaded && !force)) return;
    set({ loading: true, error: null });
    try {
      const result = await api.mounts();
      set({ mounts: result.items, loading: false, loaded: true, error: null });
    } catch (error) {
      set({
        loading: false,
        loaded: true,
        error: safeErrorMessage(error instanceof Error ? error.message : String(error)),
      });
    }
  },
  reset: () => set({ mounts: [], loading: false, error: null, loaded: false }),
}));

export function sortMountsByPreference(mounts: MountView[], mountOrder: Record<string, string[]>): MountView[] {
  const byKind = new Map<string, MountView[]>();
  for (const mount of mounts) {
    const list = byKind.get(mount.kind) || [];
    list.push(mount);
    byKind.set(mount.kind, list);
  }
  const ordered: MountView[] = [];
  for (const [kind, list] of byKind.entries()) {
    const customOrder = mountOrder[kind];
    if (!customOrder?.length) {
      ordered.push(...list);
      continue;
    }
    const indexMap = new Map(customOrder.map((path, index) => [normalizePath(path), index]));
    ordered.push(
      ...[...list].sort((a, b) => {
        const ai = indexMap.get(normalizePath(a.path));
        const bi = indexMap.get(normalizePath(b.path));
        if (ai !== undefined && bi !== undefined) return ai - bi;
        if (ai !== undefined) return -1;
        if (bi !== undefined) return 1;
        return 0;
      }),
    );
  }
  return ordered;
}
