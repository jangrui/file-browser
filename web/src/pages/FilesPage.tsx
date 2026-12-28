import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { KeyboardEvent as ReactKeyboardEvent } from 'react';
import { App as AntApp, Empty, Pagination, Spin, Tag, Button } from 'antd';
import type { InputRef, MenuProps } from 'antd';
import { useSearchParams } from 'react-router-dom';
import { api, downloadUrl, expectList } from '../api/client';
import { ErrorBlock, LoadingBlock } from '../components/Common';
import PreviewModal from '../components/PreviewModal';
import { useWorkspaceDnd } from '../components/dnd/WorkspaceDndProvider';
import { DropZoneOverlay } from '../components/files/DropZoneOverlay';
import { FileGridView } from '../components/files/FileGridView';
import { FileSelectionBar } from '../components/files/FileSelectionBar';
import { FileTableView } from '../components/files/FileTableView';
import { FileToolbar } from '../components/files/FileToolbar';
import { NameDialog, type NameDialogState, type NameMode } from '../components/files/NameDialog';
import { PathBar } from '../components/files/PathBar';
import { TaskDialog, type TaskMode } from '../components/files/TaskDialog';
import { AppIcon } from '../components/ui/AppIcon';
import { formatError, useFeedback } from '../hooks/useFeedback';
import { useMounts } from '../store/mounts';
import { usePreferences } from '../store/preferences';
import { useSession } from '../store/session';
import { useTransfers } from '../store/transfers';
import { useUiStore } from '../store/ui';
import type { FileInfo, HistoryEntry, SearchResult } from '../types';
import { uploadCandidates, type UploadCandidate } from '../upload';
import {
  filePath,
  joinPath,
  normalizePath,
  pathMount,
  relativeSegments,
  validateName,
} from '../utils';

function searchFile(item: SearchResult): FileInfo {
  const path = normalizePath(String(item.path || '/'));
  const name = String(item.name || path.split('/').filter(Boolean).at(-1) || '');
  return {
    name,
    path,
    size: Number.isFinite(Number(item.size)) ? Number(item.size) : Number.NaN,
    is_dir: item.is_dir === true,
    mod_time: String(item.mod_time || ''),
    mime: typeof item.mime === 'string' ? item.mime : '',
  };
}

function readDirectory(reader: FileSystemDirectoryReader): Promise<FileSystemEntry[]> {
  return new Promise((resolve, reject) => {
    const all: FileSystemEntry[] = [];
    const next = () => {
      reader.readEntries((entries) => {
        if (!entries.length) {
          resolve(all);
          return;
        }
        all.push(...entries);
        next();
      }, reject);
    };
    next();
  });
}

function fileFromEntry(entry: FileSystemFileEntry): Promise<File> {
  return new Promise((resolve, reject) => entry.file(resolve, reject));
}

async function candidatesFromEntry(entry: FileSystemEntry, prefix: string[] = []): Promise<UploadCandidate[]> {
  if (entry.isFile) {
    const file = await fileFromEntry(entry as FileSystemFileEntry);
    return [{ file, relativePath: [...prefix, entry.name] }];
  }
  if (!entry.isDirectory) return [];
  const currentPrefix = [...prefix, entry.name];
  const children = await readDirectory((entry as FileSystemDirectoryEntry).createReader());
  const nested = await Promise.all(children.map((child) => candidatesFromEntry(child, currentPrefix)));
  return nested.flat();
}

async function candidatesFromDrop(dataTransfer: DataTransfer): Promise<UploadCandidate[]> {
  const entries = Array.from(dataTransfer.items)
    .map((item) => item.webkitGetAsEntry())
    .filter((entry): entry is FileSystemEntry => Boolean(entry));
  if (entries.length) {
    const groups = await Promise.all(entries.map((entry) => candidatesFromEntry(entry)));
    return groups.flat();
  }
  return Array.from(dataTransfer.files).map((file) => ({ file, relativePath: relativeSegments(file) }));
}

function isEditableTarget(target: EventTarget | null): boolean {
  return target instanceof HTMLElement && Boolean(target.closest('input, textarea, select, [contenteditable="true"]'));
}

export default function FilesPage() {
  const [searchParams, setSearchParams] = useSearchParams();
  const rawPath = searchParams.get('path');
  const currentPath = normalizePath(rawPath || '/');
  const { mounts, loading: mountsLoading, error: mountsError, load: loadMounts } = useMounts();
  const { info, me } = useSession();
  const { modal } = AntApp.useApp();
  const feedback = useFeedback();
  const setShortcutsOpen = useUiStore((state) => state.setShortcutsOpen);
  const { fileRefreshTick } = useWorkspaceDnd();
  const transferSuccessTick = useTransfers((state) => state.lastSuccessTick);

  const {
    showHidden,
    setShowHidden,
    filesView: view,
    setFilesView: setView,
    filesSort: sort,
    setFilesSort: setSort,
    filesOrder: order,
    setFilesOrder: setOrder,
    filesPageSize: pageSize,
    setFilesPageSize: setPageSize,
  } = usePreferences();

  const [items, setItems] = useState<FileInfo[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [page, setPage] = useState(1);
  const [searchDraft, setSearchDraft] = useState('');
  const [searchTerm, setSearchTerm] = useState('');
  const [searchAtMountRoot, setSearchAtMountRoot] = useState(false);
  const [searchTruncated, setSearchTruncated] = useState(false);
  const [selectedKeys, setSelectedKeys] = useState<string[]>([]);
  const [refreshTick, setRefreshTick] = useState(0);
  const [pathEditing, setPathEditing] = useState(false);
  const [recent, setRecent] = useState<HistoryEntry[]>([]);
  const [historyError, setHistoryError] = useState<string | null>(null);
  const [previewFile, setPreviewFile] = useState<FileInfo | null>(null);
  const [dragging, setDragging] = useState(false);

  const [nameDialog, setNameDialog] = useState<(NameDialogState & { item?: FileInfo }) | null>(null);
  const [nameValue, setNameValue] = useState('');
  const [nameError, setNameError] = useState<string | null>(null);
  const [nameSubmitting, setNameSubmitting] = useState(false);

  const [taskMode, setTaskMode] = useState<TaskMode | null>(null);
  const [taskDest, setTaskDest] = useState(currentPath);
  const [compressionFormat, setCompressionFormat] = useState('zip');
  const [shareTarget, setShareTarget] = useState<'group' | 'public' | 'user'>('group');
  const [shareTargetId, setShareTargetId] = useState('');
  const [taskSubmitting, setTaskSubmitting] = useState(false);

  const fileInputRef = useRef<HTMLInputElement>(null);
  const folderInputRef = useRef<HTMLInputElement>(null);
  const searchInputRef = useRef<InputRef>(null);
  const dragDepth = useRef(0);
  const historyAddRef = useRef('');
  const loadSeqRef = useRef(0);

  const currentMount = pathMount(currentPath, mounts);
  const mountRoot = currentMount?.path;
  const searchPath = searchAtMountRoot && mountRoot ? mountRoot : currentPath;
  const readOnly = currentPath === '/' || Boolean(currentMount?.read_only);
  const combinedRefreshTick = refreshTick + fileRefreshTick + transferSuccessTick;

  const selectedItems = useMemo(
    () => items.filter((item) => selectedKeys.includes(normalizePath(filePath(item, currentPath)))),
    [currentPath, items, selectedKeys],
  );
  const directorySuggestions = useMemo(() => [
    ...(currentPath === '/' ? [] : [{ value: currentPath, label: `当前目录 · ${currentPath}` }]),
    ...items.filter((item) => item.is_dir && item.path !== currentPath).map((item) => ({
      value: normalizePath(item.path),
      label: `子目录 · ${item.name}`,
    })),
  ], [currentPath, items]);
  const groupOptions = useMemo(() => (me?.groups || []).map((group) => ({
    value: String(group.group_id),
    label: group.display_name || group.name,
  })), [me?.groups]);

  const rowPath = useCallback((item: FileInfo) => normalizePath(filePath(item, currentPath)), [currentPath]);

  function navigateTo(path: string) {
    const next = normalizePath(path);
    setPage(1);
    setSelectedKeys([]);
    setSearchDraft('');
    setSearchTerm('');
    setPathEditing(false);
    setSearchParams({ path: next });
  }

  useEffect(() => {
    if (!rawPath && !mountsLoading && mounts.length) {
      const preferred = mounts.find((mount) => mount.kind === 'home') || mounts[0];
      setSearchParams({ path: normalizePath(preferred.path) }, { replace: true });
    }
  }, [mounts, mountsLoading, rawPath, setSearchParams]);

  useEffect(() => {
    setSelectedKeys([]);
    setPage(1);
    setSearchDraft('');
    setSearchTerm('');
    setSearchAtMountRoot(false);
  }, [currentPath]);

  useEffect(() => {
    folderInputRef.current?.setAttribute('webkitdirectory', '');
    folderInputRef.current?.setAttribute('directory', '');
    folderInputRef.current?.setAttribute('multiple', '');
  }, []);

  const refreshHistory = useCallback(async () => {
    if (!currentMount) {
      setRecent([]);
      setHistoryError(null);
      return;
    }
    try {
      const response = await api.history(currentMount.key);
      const list = expectList<HistoryEntry>(response, '/path-history');
      setRecent(list.items.slice(0, 15));
      setHistoryError(null);
    } catch (reason) {
      setHistoryError(formatError(reason));
    }
  }, [currentMount]);

  useEffect(() => {
    const seq = ++loadSeqRef.current;
    async function load() {
      setLoading(true);
      setLoadError(null);
      try {
        if (searchTerm.trim()) {
          const response = await api.search({
            path: searchPath,
            q: searchTerm.trim(),
            limit: 500,
            show_hidden: showHidden ? 1 : undefined,
          });
          const list = expectList<SearchResult>(response, '/search');
          const mapped = list.items.map(searchFile).filter((item) => item.path);
          const sorted = [...mapped].sort((a, b) => {
            if (a.is_dir !== b.is_dir) return a.is_dir ? -1 : 1;
            const factor = order === 'asc' ? 1 : -1;
            if (sort === 'size') return ((a.size || 0) - (b.size || 0)) * factor;
            if (sort === 'mtime') return (a.mod_time || '').localeCompare(b.mod_time || '') * factor;
            return a.name.localeCompare(b.name, 'zh-CN') * factor;
          });
          if (seq !== loadSeqRef.current) return;
          setItems(sorted.slice((page - 1) * pageSize, page * pageSize));
          setTotal(sorted.length);
          setSearchTruncated(response.truncated === true);
        } else {
          const response = await api.list({
            path: currentPath,
            sort,
            order,
            page,
            page_size: pageSize,
            show_hidden: showHidden ? 1 : undefined,
          });
          const list = expectList<FileInfo>(response, '/fs/list');
          if (seq !== loadSeqRef.current) return;
          setItems(list.items);
          setTotal(list.total);
          setSearchTruncated(false);
          const historyKey = `${currentMount?.key || ''}|${currentPath}`;
          if (currentMount && historyKey !== historyAddRef.current) {
            historyAddRef.current = historyKey;
            void api.addHistory(currentPath, currentMount.key)
              .then(() => refreshHistory())
              .catch((reason) => setHistoryError(formatError(reason)));
          }
        }
      } catch (reason) {
        if (seq === loadSeqRef.current) setLoadError(formatError(reason));
      } finally {
        if (seq === loadSeqRef.current) setLoading(false);
      }
    }
    void load();
  }, [combinedRefreshTick, currentMount, currentPath, order, page, pageSize, refreshHistory, searchPath, searchTerm, showHidden, sort]);

  useEffect(() => {
    void refreshHistory();
  }, [refreshHistory, combinedRefreshTick]);

  function submissionSearch() {
    setSearchAtMountRoot(false);
    setSearchTerm(searchDraft.trim());
    setPage(1);
    setSelectedKeys([]);
  }

  function toggleSelected(item: FileInfo, checked?: boolean) {
    const path = rowPath(item);
    setSelectedKeys((current) => {
      const exists = current.includes(path);
      if (checked === true || (!exists && checked === undefined)) return [...current, path];
      if (checked === false || exists) return current.filter((value) => value !== path);
      return current;
    });
  }

  function selectForContext(item: FileInfo) {
    const path = rowPath(item);
    setSelectedKeys((current) => (current.includes(path) ? current : [path]));
  }

  function openItem(item: FileInfo) {
    if (item.is_dir) {
      navigateTo(item.path);
      return;
    }
    setPreviewFile(item);
  }

  function openNameDialog(mode: NameMode, item?: FileInfo) {
    setNameDialog({ mode, itemName: item?.name, item });
    setNameValue(mode === 'rename' ? item?.name || '' : '');
    setNameError(null);
  }

  async function submitNameDialog() {
    if (!nameDialog) return;
    const message = validateName(nameValue);
    if (message) {
      setNameError(message);
      return;
    }
    setNameSubmitting(true);
    setNameError(null);
    try {
      if (nameDialog.mode === 'mkdir') {
        await api.mkdir(joinPath(currentPath, nameValue));
        feedback.success('文件夹已创建');
      } else if (nameDialog.mode === 'touch') {
        await api.touch(joinPath(currentPath, nameValue));
        feedback.success('文件已创建');
      } else if (nameDialog.item) {
        await api.rename(rowPath(nameDialog.item), nameValue);
        feedback.success('名称已更新');
      }
      setNameDialog(null);
      setSelectedKeys([]);
      setRefreshTick((value) => value + 1);
    } catch (reason) {
      setNameError(formatError(reason));
    } finally {
      setNameSubmitting(false);
    }
  }

  function requireSelection(action: string): string[] | null {
    if (!selectedItems.length) {
      feedback.error(new Error(`请先选择要${action}的文件或文件夹`), '未选择项目');
      return null;
    }
    return selectedItems.map(rowPath);
  }

  function requireWritable(action: string): boolean {
    if (readOnly || selectedItems.some((item) => item.read_only)) {
      feedback.error(new Error('当前空间或项目为只读'), `无法${action}`);
      return false;
    }
    return true;
  }

  function deleteSelected() {
    const paths = requireSelection('删除');
    if (!paths || !requireWritable('删除')) return;
    const modes = new Set(paths.map((path) => pathMount(path, mounts)?.delete_mode));
    const trash = modes.size === 1 && modes.has('trash');
    if (!trash && !(modes.size === 1 && modes.has('permanent'))) {
      feedback.error(new Error('请分别选择删除策略一致且支持删除的项目'), '无法确认删除方式');
      return;
    }
    const action = trash ? '移入回收站' : '永久删除';
    modal.confirm({
      title: trash ? `将 ${paths.length} 个项目移入回收站？` : `永久删除 ${paths.length} 个项目？`,
      content: trash ? '操作完成后可在回收站恢复。' : '操作完成后无法通过回收站恢复。',
      okText: action,
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api.createTask({ type: 'delete', sources: paths, options: trash ? { require_trash: true } : undefined });
          feedback.success(`${action}任务已提交`);
          useTransfers.getState().triggerTasksRefresh();
          setSelectedKeys([]);
          setRefreshTick((value) => value + 1);
        } catch (error) {
          feedback.error(error, '删除任务提交失败');
          throw error;
        }
      },
    });
  }

  async function changeOwnership() {
    const paths = requireSelection('修改权限归属');
    if (!paths || !requireWritable('修改权限归属')) return;
    try {
      await api.chown(paths, true);
      feedback.success('权限归属已更新');
      setRefreshTick((value) => value + 1);
    } catch (error) {
      feedback.error(error, '权限归属更新失败');
    }
  }

  function startTaskDialog(mode: TaskMode) {
    if (mode !== 'internal') {
      const paths = requireSelection(mode === 'copy' ? '复制' : mode === 'move' ? '移动' : mode === 'compress' ? '压缩' : '解压');
      if (!paths || ((mode === 'compress' || mode === 'move') && !requireWritable(mode === 'compress' ? '压缩' : '移动'))) return;
    } else if (!requireSelection('共享')) {
      return;
    }
    setTaskDest(mode === 'compress' || mode === 'internal' ? '' : currentPath);
    setShareTarget('group');
    setShareTargetId('');
    setTaskMode(mode);
  }

  async function submitTaskDialog() {
    if (!taskMode) return;
    const paths = requireSelection(taskMode === 'internal' ? '共享' : '处理');
    if (!paths) return;
    setTaskSubmitting(true);
    try {
      if (taskMode === 'internal') {
        if (shareTarget !== 'public' && !shareTargetId.trim()) {
          throw new Error(shareTarget === 'user' ? '请输入接收方账号' : '请选择目标用户组');
        }
        await api.internalShare({
          paths,
          target: shareTarget,
          ...(shareTarget === 'user' ? { target_username: shareTargetId.trim() } : { target_id: shareTarget === 'public' ? 0 : Number(shareTargetId) }),
          ...(taskDest.trim() ? { dest: normalizePath(taskDest) } : {}),
        });
        feedback.success('内部共享请求已提交');
      } else {
        if (taskMode !== 'compress' && !taskDest.trim()) throw new Error('请填写目标目录');
        const dest = taskDest.trim() ? normalizePath(taskDest) : '';
        if (taskMode === 'copy' && pathMount(dest, mounts)?.read_only) throw new Error('目标目录为只读');
        const extra = taskMode === 'compress'
          ? { archive_format: compressionFormat }
          : taskMode === 'copy' ? { copy_to_directory: true } : undefined;
        await api.createTask({
          type: taskMode,
          sources: paths,
          ...(dest ? { dest } : {}),
          ...(extra ? { options: extra } : {}),
        });
        feedback.success('后台任务已提交');
        if (taskMode === 'copy') useTransfers.getState().setOpen(true);
      }
      useTransfers.getState().triggerTasksRefresh();
      setTaskMode(null);
      if (taskMode === 'move' || taskMode === 'extract') {
        setSelectedKeys([]);
        setRefreshTick((value) => value + 1);
      }
    } catch (reason) {
      feedback.error(reason, '任务提交失败');
    } finally {
      setTaskSubmitting(false);
    }
  }

  async function beginUpload(candidates: UploadCandidate[], destPath = currentPath) {
    if (!candidates.length) {
      feedback.info('没有发现可上传的文件');
      return;
    }
    if (info?.features?.tus === false) {
      feedback.error(new Error('当前实例未启用断点续传，暂时无法上传'), '无法上传');
      return;
    }
    const chunkSize = Number(info?.upload?.chunk_size || 8 * 1024 * 1024);
    try {
      await uploadCandidates(candidates, destPath, Number.isFinite(chunkSize) ? chunkSize : 8 * 1024 * 1024, {
        onSuccess: () => setRefreshTick((value) => value + 1),
      });
      feedback.success(`已将 ${candidates.length} 个文件加入上传队列（目标：${destPath}）`);
    } catch (error) {
      feedback.error(error, '无法开始上传');
    }
  }

  async function handleFileInput(files: FileList | null) {
    if (!files?.length) return;
    const candidates = Array.from(files).map((file) => ({
      file,
      relativePath: relativeSegments(file),
    }));
    await beginUpload(candidates, currentPath);
  }

  async function dropFiles(event: React.DragEvent<HTMLElement>, targetPath = currentPath) {
    event.preventDefault();
    dragDepth.current = 0;
    setDragging(false);
    const targetMount = pathMount(targetPath, mounts);
    if (targetPath === '/' || targetMount?.read_only) {
      feedback.error(new Error('目标空间为只读，不能上传'), '上传被拒绝');
      return;
    }
    try {
      const candidates = await candidatesFromDrop(event.dataTransfer);
      await beginUpload(candidates, targetPath);
    } catch (error) {
      feedback.error(error, '读取拖拽文件失败');
    }
  }

  function downloadSelected() {
    const paths = selectedItems.length ? selectedItems.map(rowPath) : items.map(rowPath);
    if (!paths.length) {
      feedback.info('当前目录没有可下载项目');
      return;
    }
    window.location.assign(downloadUrl(paths));
  }

  function onRowKeyDown(event: ReactKeyboardEvent<HTMLElement>, item: FileInfo, index: number) {
    if (event.key === 'Enter') {
      event.preventDefault();
      openItem(item);
    } else if (event.key === ' ') {
      event.preventDefault();
      toggleSelected(item);
    } else if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      event.preventDefault();
      const next = event.key === 'ArrowDown' ? index + 1 : index - 1;
      const row = document.querySelector<HTMLElement>(`[data-file-index="${next}"]`);
      row?.focus();
    }
  }

  useEffect(() => {
    function onKeyDown(event: KeyboardEvent) {
      if (isEditableTarget(event.target)) {
        if (event.key === 'Escape') {
          setPathEditing(false);
          setSearchDraft(searchTerm);
        }
        return;
      }
      const modifier = event.ctrlKey || event.metaKey;
      if (modifier && event.key.toLowerCase() === 'u') {
        event.preventDefault();
        if (!readOnly) fileInputRef.current?.click();
      } else if (modifier && event.key.toLowerCase() === 'n') {
        event.preventDefault();
        if (!readOnly) openNameDialog('mkdir');
      } else if (modifier && event.key.toLowerCase() === 'f') {
        event.preventDefault();
        searchInputRef.current?.focus();
      } else if (modifier && event.key.toLowerCase() === 'a') {
        event.preventDefault();
        setSelectedKeys(items.map(rowPath));
      } else if (event.key === 'F2' && selectedItems.length === 1) {
        event.preventDefault();
        openNameDialog('rename', selectedItems[0]);
      } else if (event.key === 'Delete') {
        event.preventDefault();
        deleteSelected();
      } else if (event.key === 'Escape') {
        setSelectedKeys([]);
        setShortcutsOpen(false);
      } else if (event.key === '?') {
        setShortcutsOpen(true);
      }
    }
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  });

  const contextItems: MenuProps['items'] = [
    {
      key: 'open',
      label: selectedItems.length === 1 ? '打开' : '打开第一项',
      icon: <AppIcon name="folderOpen" size="sm" />,
      disabled: !selectedItems.length,
      onClick: () => selectedItems[0] && openItem(selectedItems[0]),
    },
    {
      key: 'download',
      label: '下载所选',
      icon: <AppIcon name="download" size="sm" />,
      disabled: !selectedItems.length,
      onClick: downloadSelected,
    },
    { type: 'divider' },
    {
      key: 'rename',
      label: '重命名',
      icon: <AppIcon name="edit" size="sm" />,
      disabled: selectedItems.length !== 1 || readOnly,
      onClick: () => selectedItems[0] && openNameDialog('rename', selectedItems[0]),
    },
    {
      key: 'copy',
      label: '复制到…',
      icon: <AppIcon name="copy" size="sm" />,
      onClick: () => startTaskDialog('copy'),
    },
    {
      key: 'move',
      label: '移动到…',
      icon: <AppIcon name="move" size="sm" />,
      disabled: readOnly,
      onClick: () => startTaskDialog('move'),
    },
    {
      key: 'compress',
      label: '压缩',
      icon: <AppIcon name="compress" size="sm" />,
      disabled: readOnly,
      onClick: () => startTaskDialog('compress'),
    },
    {
      key: 'extract',
      label: '解压',
      icon: <AppIcon name="extract" size="sm" />,
      disabled: readOnly,
      onClick: () => startTaskDialog('extract'),
    },
    {
      key: 'share',
      label: '共享到…',
      icon: <AppIcon name="share" size="sm" />,
      disabled: readOnly,
      onClick: () => startTaskDialog('internal'),
    },
    {
      key: 'chown',
      label: '更新权限归属',
      icon: <AppIcon name="chown" size="sm" />,
      disabled: readOnly,
      onClick: () => void changeOwnership(),
    },
    { type: 'divider' },
    {
      key: 'delete',
      label: '删除…',
      icon: <AppIcon name="trash" size="sm" />,
      danger: true,
      disabled: readOnly,
      onClick: deleteSelected,
    },
  ];

  if (!rawPath && (mountsLoading || !mounts.length)) {
    return mountsError ? (
      <div className="page-body">
        <ErrorBlock error={mountsError} title="存储空间加载失败" onRetry={() => void loadMounts(true)} />
      </div>
    ) : <LoadingBlock text="正在加载存储空间" />;
  }

  return (
    <div
      className={`files-page fb-page-enter${dragging ? ' is-dragging' : ''}`}
      onDragEnter={(event) => {
        if (!event.dataTransfer.types.includes('Files')) return;
        event.preventDefault();
        dragDepth.current += 1;
        setDragging(true);
      }}
      onDragOver={(event) => {
        if (event.dataTransfer.types.includes('Files')) event.preventDefault();
      }}
      onDragLeave={(event) => {
        if (!event.dataTransfer.types.includes('Files')) return;
        event.preventDefault();
        dragDepth.current -= 1;
        if (dragDepth.current <= 0) {
          dragDepth.current = 0;
          setDragging(false);
        }
      }}
      onDrop={(event) => {
        if (event.dataTransfer.files?.length) {
          void dropFiles(event, currentPath);
        } else {
          dragDepth.current = 0;
          setDragging(false);
        }
      }}
    >
      <input
        ref={fileInputRef}
        type="file"
        multiple
        hidden
        onChange={(event) => {
          void handleFileInput(event.target.files);
          event.target.value = '';
        }}
      />
      <input
        ref={folderInputRef}
        type="file"
        hidden
        onChange={(event) => {
          void handleFileInput(event.target.files);
          event.target.value = '';
        }}
      />

      <PathBar
        currentPath={currentPath}
        readOnly={readOnly}
        recent={recent}
        historyError={historyError}
        pathEditing={pathEditing}
        setPathEditing={setPathEditing}
        onNavigate={navigateTo}
        onRefresh={() => setRefreshTick((value) => value + 1)}
      />

      <section className="file-surface" aria-label="文件工作区">
        <FileToolbar
          readOnly={readOnly}
          hasItems={Boolean(items.length)}
          selectedCount={selectedItems.length}
          showHidden={showHidden}
          searchDraft={searchDraft}
          sort={sort}
          order={order}
          view={view}
          contextItems={contextItems}
          searchInputRef={searchInputRef}
          onUploadFiles={() => fileInputRef.current?.click()}
          onUploadFolder={() => folderInputRef.current?.click()}
          onCreateFolder={() => openNameDialog('mkdir')}
          onCreateFile={() => openNameDialog('touch')}
          onDownload={downloadSelected}
          onToggleHidden={() => {
            setShowHidden(!showHidden);
            setPage(1);
            setSelectedKeys([]);
          }}
          onSearchDraftChange={(value) => {
            setSearchDraft(value);
            if (!value) {
              setSearchTerm('');
              setPage(1);
            }
          }}
          onSearchSubmit={submissionSearch}
          onSortChange={(value) => {
            setSort(value);
            setPage(1);
          }}
          onToggleOrder={() => {
            setOrder(order === 'asc' ? 'desc' : 'asc');
            setPage(1);
          }}
          onViewChange={setView}
        />

        <FileSelectionBar
          count={selectedItems.length}
          readOnly={readOnly}
          onCopy={() => startTaskDialog('copy')}
          onMove={() => startTaskDialog('move')}
          onShare={() => startTaskDialog('internal')}
          onDownload={downloadSelected}
          onDelete={deleteSelected}
          onClear={() => setSelectedKeys([])}
        />

        {searchTerm ? (
          <div className="search-summary">
            <span title={searchPath}>搜索目录 {searchPath}</span>
            {!loading && !loadError ? <span>“{searchTerm}”已显示 {total} 项匹配</span> : null}
            {!loading && !loadError && searchTruncated ? <Tag color="warning">结果不完整，请缩小搜索范围或细化关键词</Tag> : null}
            {mountRoot && mountRoot !== currentPath ? (
              <Button type="link" size="small" onClick={() => {
                setSearchAtMountRoot(!searchAtMountRoot);
                setPage(1);
                setSelectedKeys([]);
              }}>
                {searchAtMountRoot ? '在当前目录搜索' : '在空间根目录搜索'}
              </Button>
            ) : null}
            <Button
              type="link"
              size="small"
              onClick={() => {
                setSearchDraft('');
                setSearchTerm('');
                setPage(1);
              }}
            >
              退出搜索
            </Button>
          </div>
        ) : null}

        {loadError ? (
          <div className="file-error">
            <ErrorBlock compact error={loadError} onRetry={() => setRefreshTick((value) => value + 1)} />
          </div>
        ) : null}

        <div className="file-content" aria-busy={loading}>
          {loading ? <div className="file-loading" role="status"><Spin /><span>正在读取文件</span></div> : null}
          {!items.length && !loading && !loadError ? (
            <Empty
              image={Empty.PRESENTED_IMAGE_SIMPLE}
              description={searchTerm ? '没有匹配的文件，请尝试其他关键词。' : readOnly ? '这个只读目录暂无文件。' : '此目录还没有文件。'}
            >
              {!searchTerm && !readOnly ? (
                <Button icon={<AppIcon name="upload" size="sm" />} onClick={() => fileInputRef.current?.click()}>
                  上传文件
                </Button>
              ) : null}
            </Empty>
          ) : view === 'list' ? (
            <FileTableView
              items={items}
              currentPath={currentPath}
              readOnly={readOnly}
              selectedKeys={selectedKeys}
              selectedItems={selectedItems}
              searchTerm={searchTerm}
              contextItems={contextItems}
              onSelectKeysChange={setSelectedKeys}
              onSelectForContext={selectForContext}
              onOpenItem={openItem}
              onRowKeyDown={onRowKeyDown}
              onExternalDropToFolder={(event, folderPath) => void dropFiles(event, folderPath)}
            />
          ) : (
            <FileGridView
              items={items}
              currentPath={currentPath}
              readOnly={readOnly}
              selectedKeys={selectedKeys}
              selectedItems={selectedItems}
              thumbEnabled={info?.features?.thumb !== false}
              showParentPath={Boolean(searchTerm)}
              contextItems={contextItems}
              onToggleSelected={toggleSelected}
              onSelectForContext={selectForContext}
              onOpenItem={openItem}
              onRowKeyDown={onRowKeyDown}
              onExternalDropToFolder={(event, folderPath) => void dropFiles(event, folderPath)}
            />
          )}
        </div>

        <div className="file-footer">
          <span>{searchTerm ? `显示 ${total} 项匹配` : `共 ${total} 项`}</span>
          <Pagination
            current={page}
            pageSize={pageSize}
            total={total}
            showSizeChanger
            hideOnSinglePage={total <= 20 && page === 1}
            pageSizeOptions={[20, 50, 100, 200]}
            onChange={(nextPage, nextSize) => {
              setPage(nextSize !== pageSize ? 1 : nextPage);
              setPageSize(nextSize);
            }}
          />
        </div>
      </section>

      <DropZoneOverlay visible={dragging} readOnly={readOnly} targetPath={currentPath} />

      <PreviewModal
        file={previewFile}
        siblings={items}
        features={info?.features}
        onClose={() => {
          setPreviewFile(null);
          setRefreshTick((value) => value + 1);
        }}
        onChangeFile={setPreviewFile}
      />

      <NameDialog
        dialog={nameDialog}
        value={nameValue}
        error={nameError}
        submitting={nameSubmitting}
        onChange={(value) => {
          setNameValue(value);
          setNameError(null);
        }}
        onSubmit={() => void submitNameDialog()}
        onCancel={() => setNameDialog(null)}
      />

      <TaskDialog
        mode={taskMode}
        selectedCount={selectedItems.length}
        copyTargets={taskMode === 'copy' && taskDest.trim()
          ? selectedItems.map((item) => joinPath(normalizePath(taskDest), item.name))
          : []}
        submitting={taskSubmitting}
        dest={taskDest}
        compressionFormat={compressionFormat}
        shareTarget={shareTarget}
        shareTargetId={shareTargetId}
        directorySuggestions={directorySuggestions}
        groupOptions={groupOptions}
        onDestChange={setTaskDest}
        onCompressionFormatChange={setCompressionFormat}
        onShareTargetChange={setShareTarget}
        onShareTargetIdChange={setShareTargetId}
        onSubmit={() => void submitTaskDialog()}
        onCancel={() => setTaskMode(null)}
      />
    </div>
  );
}
