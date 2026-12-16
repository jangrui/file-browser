import { createContext, useCallback, useContext, useMemo, useState } from 'react';
import type { ReactNode } from 'react';
import {
  DndContext,
  DragOverlay,
  KeyboardSensor,
  PointerSensor,
  closestCenter,
  pointerWithin,
  useSensor,
  useSensors,
} from '@dnd-kit/core';
import type { CollisionDetection, DragEndEvent, DragOverEvent, DragStartEvent } from '@dnd-kit/core';
import { arrayMove, sortableKeyboardCoordinates } from '@dnd-kit/sortable';
import { App as AntApp } from 'antd';
import { api } from '../../api/client';
import { useFeedback } from '../../hooks/useFeedback';
import { sortMountsByPreference, useMounts } from '../../store/mounts';
import { usePreferences } from '../../store/preferences';
import { useTransfers } from '../../store/transfers';
import { normalizePath } from '../../utils';
import FileIcon from '../FileIcon';
import { AppIcon } from '../ui/AppIcon';
import type { ActiveDragData, DropValidationResult, FolderDropData } from './types';
import { validateFileDrop } from './validation';

interface WorkspaceDndContextValue {
  activeDrag: ActiveDragData | null;
  overId: string | null;
  overValidation: DropValidationResult | null;
  requestFileRefresh: () => void;
  fileRefreshTick: number;
}

const WorkspaceDndContext = createContext<WorkspaceDndContextValue>({
  activeDrag: null,
  overId: null,
  overValidation: null,
  requestFileRefresh: () => undefined,
  fileRefreshTick: 0,
});

export function useWorkspaceDnd() {
  return useContext(WorkspaceDndContext);
}

export function WorkspaceDndProvider({ children }: { children: ReactNode }) {
  const feedback = useFeedback();
  const { modal } = AntApp.useApp();
  const mounts = useMounts((state) => state.mounts);
  const mountOrder = usePreferences((state) => state.mountOrder);
  const setKindMountOrder = usePreferences((state) => state.setKindMountOrder);
  const setTransferOpen = useTransfers((state) => state.setOpen);
  const triggerTasksRefresh = useTransfers((state) => state.triggerTasksRefresh);

  const [activeDrag, setActiveDrag] = useState<ActiveDragData | null>(null);
  const [overId, setOverId] = useState<string | null>(null);
  const [overTarget, setOverTarget] = useState<FolderDropData | null>(null);
  const [fileRefreshTick, setFileRefreshTick] = useState(0);

  const requestFileRefresh = useCallback(() => {
    setFileRefreshTick((value) => value + 1);
  }, []);

  const sensors = useSensors(
    useSensor(PointerSensor, {
      activationConstraint: { distance: 8 },
    }),
    useSensor(KeyboardSensor, {
      coordinateGetter: sortableKeyboardCoordinates,
    }),
  );

  const overValidation = useMemo<DropValidationResult | null>(() => {
    if (!activeDrag || activeDrag.type !== 'file-move' || !overTarget) return null;
    return validateFileDrop(activeDrag.sources, overTarget.destPath, overTarget.readOnly, mounts);
  }, [activeDrag, mounts, overTarget]);

  const executeFileMove = useCallback(async (sources: string[], destPath: string) => {
    try {
      await api.createTask({ type: 'move', sources, dest: destPath });
      feedback.success(`已提交移动 ${sources.length} 个项目至 ${destPath}`);
      setTransferOpen(true);
      triggerTasksRefresh();
      requestFileRefresh();
      window.setTimeout(() => {
        triggerTasksRefresh();
        requestFileRefresh();
      }, 400);
    } catch (reason) {
      feedback.error(reason, '移动文件失败');
    }
  }, [feedback, requestFileRefresh, setTransferOpen, triggerTasksRefresh]);

  function handleDragStart(event: DragStartEvent) {
    const data = event.active.data.current as ActiveDragData | undefined;
    setActiveDrag(data || null);
    setOverId(null);
    setOverTarget(null);
  }

  function handleDragOver(event: DragOverEvent) {
    const over = event.over;
    if (!over) {
      setOverId(null);
      setOverTarget(null);
      return;
    }
    setOverId(String(over.id));
    const data = over.data.current as FolderDropData | undefined;
    setOverTarget(data?.accept === 'file-move' ? data : null);
  }

  function resetDragState() {
    setActiveDrag(null);
    setOverId(null);
    setOverTarget(null);
  }

  function handleDragEnd(event: DragEndEvent) {
    const dragData = event.active.data.current as ActiveDragData | undefined;
    const over = event.over;
    resetDragState();

    if (!dragData || !over) return;

    if (dragData.type === 'mount-sort') {
      const overData = over.data.current as { type?: string; kind?: string; mountPath?: string } | undefined;
      if (!overData || overData.type !== 'mount-sort' || overData.kind !== dragData.kind) return;
      if (dragData.mountPath === overData.mountPath) return;

      const ordered = sortMountsByPreference(
        mounts.filter((item) => item.kind === dragData.kind),
        mountOrder,
      ).map((item) => normalizePath(item.path));

      const oldIndex = ordered.indexOf(normalizePath(dragData.mountPath));
      const newIndex = ordered.indexOf(normalizePath(overData.mountPath || ''));
      if (oldIndex < 0 || newIndex < 0 || oldIndex === newIndex) return;

      setKindMountOrder(dragData.kind, arrayMove(ordered, oldIndex, newIndex));
      feedback.success('已调整存储空间排序');
      return;
    }

    if (dragData.type === 'file-move') {
      const dropData = over.data.current as FolderDropData | undefined;
      if (!dropData || dropData.accept !== 'file-move') return;

      const validation = validateFileDrop(dragData.sources, dropData.destPath, dropData.readOnly, mounts);
      if (!validation.valid) {
        feedback.error(new Error(validation.reason || '目标目录不可接收当前项目'), '无法移动');
        return;
      }

      const sourcePaths = dragData.sources.map((item) => normalizePath(item.path));
      const destPath = normalizePath(dropData.destPath);

      if (validation.crossMount || sourcePaths.length > 5) {
        modal.confirm({
          title: validation.crossMount ? '确认跨存储空间移动？' : `确认移动 ${sourcePaths.length} 个项目？`,
          content: `将 ${sourcePaths.length} 个项目移动至 ${destPath}，操作将在后台任务队列执行。`,
          okText: '确认移动',
          cancelText: '取消',
          onOk: () => executeFileMove(sourcePaths, destPath),
        });
      } else {
        void executeFileMove(sourcePaths, destPath);
      }
    }
  }

  const collisionDetection = useCallback<CollisionDetection>((args) => {
    const pointerCollisions = pointerWithin(args);
    if (pointerCollisions.length > 0) return pointerCollisions;
    if (args.active.data.current?.type === 'mount-sort') {
      return closestCenter(args);
    }
    return [];
  }, []);

  const contextValue = useMemo<WorkspaceDndContextValue>(() => ({
    activeDrag,
    overId,
    overValidation,
    requestFileRefresh,
    fileRefreshTick,
  }), [activeDrag, fileRefreshTick, overId, overValidation, requestFileRefresh]);

  return (
    <WorkspaceDndContext.Provider value={contextValue}>
      <DndContext
        sensors={sensors}
        collisionDetection={collisionDetection}
        onDragStart={handleDragStart}
        onDragOver={handleDragOver}
        onDragEnd={handleDragEnd}
        onDragCancel={resetDragState}
      >
        {children}
        <DragOverlay dropAnimation={null} zIndex={1200}>
          {activeDrag?.type === 'file-move' ? (
            <div
              className={`dnd-drag-overlay${
                overTarget && overValidation
                  ? overValidation.valid
                    ? ' is-valid'
                    : ' is-invalid'
                  : ''
              }`}
            >
              <FileIcon file={activeDrag.sources[0]} size={20} />
              <div className="dnd-drag-copy">
                <strong>
                  {activeDrag.sources.length > 1
                    ? `${activeDrag.sources[0].name} 等 ${activeDrag.sources.length} 项`
                    : activeDrag.sources[0].name}
                </strong>
                <small>
                  {overTarget && overValidation
                    ? overValidation.valid
                      ? `释放移动到 ${overTarget.label || overTarget.destPath}`
                      : overValidation.reason || '不可移动到此目录'
                    : '拖到文件夹、面包屑或侧栏空间（Esc 取消）'}
                </small>
              </div>
            </div>
          ) : activeDrag?.type === 'mount-sort' ? (
            <div className="dnd-drag-overlay is-valid">
              <AppIcon name="grip" size="md" />
              <div className="dnd-drag-copy">
                <strong>{activeDrag.label}</strong>
                <small>调整存储空间顺序</small>
              </div>
            </div>
          ) : null}
        </DragOverlay>
      </DndContext>
    </WorkspaceDndContext.Provider>
  );
}
