import type { FileInfo } from '../../types';

export interface FileMoveDragData {
  type: 'file-move';
  sources: FileInfo[];
  sourcePath: string;
}

export interface MountSortDragData {
  type: 'mount-sort';
  kind: string;
  mountPath: string;
  label: string;
}

export type ActiveDragData = FileMoveDragData | MountSortDragData;

export interface FolderDropData {
  accept: 'file-move';
  destPath: string;
  readOnly?: boolean;
  label?: string;
}

export interface DropValidationResult {
  valid: boolean;
  reason?: string;
  crossMount?: boolean;
}
