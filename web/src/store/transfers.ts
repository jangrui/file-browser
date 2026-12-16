import { create } from 'zustand';
import type { TransferRecord } from '../types';

interface TransferState {
  items: TransferRecord[];
  minimized: boolean;
  open: boolean;
  tasksLoaded: boolean;
  lastSuccessTick: number;
  refreshTasksTick: number;
  add: (record: TransferRecord) => void;
  update: (id: string, patch: Partial<TransferRecord>) => void;
  remove: (id: string) => void;
  clearFinished: () => void;
  replaceTasks: (tasks: TransferRecord[]) => void;
  restoreUploads: (items: TransferRecord[]) => void;
  setMinimized: (value: boolean) => void;
  setOpen: (value: boolean) => void;
  triggerTasksRefresh: () => void;
}

export const useTransfers = create<TransferState>((set) => ({
  items: [],
  minimized: false,
  open: false,
  tasksLoaded: false,
  lastSuccessTick: 0,
  refreshTasksTick: 0,
  add: (record) => set((state) => {
    if (state.items.some((item) => item.id === record.id)) return state;
    return { items: [record, ...state.items].slice(0, 80), open: true };
  }),
  update: (id, patch) => set((state) => {
    let becameSuccess = false;
    const items = state.items.map((item) => {
      if (item.id !== id) return item;
      if (item.status !== 'success' && patch.status === 'success') becameSuccess = true;
      return { ...item, ...patch };
    });
    return {
      items,
      lastSuccessTick: becameSuccess ? state.lastSuccessTick + 1 : state.lastSuccessTick,
    };
  }),
  remove: (id) => set((state) => ({ items: state.items.filter((item) => item.id !== id) })),
  clearFinished: () => set((state) => ({
    items: state.items.filter((item) => !['success', 'error', 'cancelled'].includes(item.status)),
  })),
  replaceTasks: (tasks) => set((state) => {
    const previousById = new Map(state.items.map((item) => [item.id, item]));
    const newlyCompleted = state.tasksLoaded && tasks.some((task) => {
      if (task.status !== 'success') return false;
      const prev = previousById.get(task.id);
      return prev?.status !== 'success';
    });
    return {
      items: [...state.items.filter((item) => item.kind !== 'task'), ...tasks],
      tasksLoaded: true,
      lastSuccessTick: newlyCompleted ? state.lastSuccessTick + 1 : state.lastSuccessTick,
    };
  }),
  restoreUploads: (items) => set({ items, tasksLoaded: false, open: false }),
  setMinimized: (minimized) => set({ minimized }),
  setOpen: (open) => set({ open }),
  triggerTasksRefresh: () => set((state) => ({ refreshTasksTick: state.refreshTasksTick + 1 })),
}));
