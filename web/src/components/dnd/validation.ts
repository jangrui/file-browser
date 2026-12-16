import type { FileInfo, MountView } from '../../types';
import { normalizePath, parentPath, pathMount } from '../../utils';
import type { DropValidationResult } from './types';

export function validateFileDrop(
  sources: FileInfo[],
  rawDestPath: string,
  destReadOnly: boolean | undefined,
  mounts: MountView[],
): DropValidationResult {
  if (!sources.length) {
    return { valid: false, reason: '未选择待移动项目' };
  }

  const destPath = normalizePath(rawDestPath);
  if (destPath === '/') {
    return { valid: false, reason: '根目录不可直接存放文件' };
  }

  const destMount = pathMount(destPath, mounts);
  if (destReadOnly || destMount?.read_only) {
    return { valid: false, reason: '目标目录或空间为只读' };
  }

  if (sources.some((item) => item.read_only)) {
    return { valid: false, reason: '包含只读项目，无法移动' };
  }

  const sourcePaths = sources.map((item) => normalizePath(item.path));
  if (sourcePaths.some((src) => parentPath(src) === destPath)) {
    return { valid: false, reason: '项目已位于该目录中' };
  }

  if (sourcePaths.some((src) => destPath === src || destPath.startsWith(`${src}/`))) {
    return { valid: false, reason: '不能移动到自身或子目录中' };
  }

  const sourceMountKeys = new Set(sourcePaths.map((src) => pathMount(src, mounts)?.key || ''));
  const crossMount = Boolean(destMount?.key && [...sourceMountKeys].some((key) => key !== destMount.key));

  return { valid: true, crossMount };
}
