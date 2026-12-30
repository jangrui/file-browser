import type { InfoStatus } from '../store/session';
import type { Branding, SystemInfo } from '../types';

export type Draft = Required<Branding>;
export type Field = keyof Branding;

export const APPEARANCE_FIELDS: Field[] = ['primary_color', 'default_theme'];
export const BRAND_FIELDS: Field[] = [
  'name', 'subtitle', 'logo_url', 'favicon_url', 'login_title', 'login_description', 'login_notice', 'footer',
];

export const FIELD_LABELS: Record<Field, string> = {
  name: '平台名称',
  subtitle: '副标题',
  logo_url: 'Logo 地址',
  favicon_url: '网页图标地址',
  primary_color: '主色',
  default_theme: '默认主题',
  login_title: '登录页标题',
  login_description: '登录页说明',
  login_notice: '登录公告',
  footer: '页脚',
};

export function toDraft(branding?: Branding): Draft {
  return {
    name: branding?.name || '',
    subtitle: branding?.subtitle || '',
    logo_url: branding?.logo_url || '',
    favicon_url: branding?.favicon_url || '',
    primary_color: branding?.primary_color || '',
    default_theme: branding?.default_theme || '',
    login_title: branding?.login_title || '',
    login_description: branding?.login_description || '',
    login_notice: branding?.login_notice || '',
    footer: branding?.footer || '',
  };
}

export function getChangedFields(draft: Draft, saved: Draft, fields: Field[]): Field[] {
  return fields.filter((field) => draft[field] !== saved[field]);
}

// 仅当系统信息成功读取后才允许保存或恢复默认，避免空表单覆盖或删除既有配置。
export function canWriteBranding(infoStatus: InfoStatus, info: SystemInfo | null): boolean {
  return infoStatus === 'ready' && info !== null;
}

export function formatPartialError(
  action: 'save' | 'reset',
  succeeded: Field[],
  failed: Field,
  pending: Field[],
  reason: string,
): string {
  const verb = action === 'save' ? '保存' : '恢复默认';
  const doneLabel = action === 'save' ? '已生效' : '已恢复';
  const parts = [`${verb}「${FIELD_LABELS[failed]}」失败：${reason}。`];
  if (succeeded.length) parts.push(`${doneLabel}：${succeeded.map((field) => FIELD_LABELS[field]).join('、')}。`);
  if (pending.length) parts.push(`未处理：${pending.map((field) => FIELD_LABELS[field]).join('、')}。`);
  if (succeeded.length || pending.length) parts.push('请核对后重试。');
  return parts.join('');
}

export function formatRefreshFailure(
  action: 'save' | 'reset',
  succeeded: Field[],
  refreshReason: string,
): string {
  const verb = action === 'save' ? '保存' : '恢复默认';
  const scope = succeeded.length ? `（${succeeded.map((field) => FIELD_LABELS[field]).join('、')}）` : '';
  return `已提交${verb}${scope}，但重新读取配置失败：${refreshReason}。请点击「重试」确认当前配置。`;
}

export interface BrandingBatchOptions {
  action: 'save' | 'reset';
  targetFields: Field[];
  draft: Draft;
  canWrite: boolean;
  put: (field: Field, value: string) => Promise<unknown>;
  remove: (field: Field) => Promise<unknown>;
  refresh: () => Promise<unknown>;
  formatErr: (reason: unknown) => string;
}

export interface BrandingBatchResult {
  ok: boolean;
  blocked: boolean;
  succeeded: Field[];
  failed: Field | null;
  pending: Field[];
  refreshFailed: boolean;
  error: string | null;
}

export interface BrandingDraftFlags {
  hasLocalEdits: boolean;
  refreshOnlyError: boolean;
  partialError: boolean;
}

export interface BrandingBatchStateUpdate extends BrandingDraftFlags {
  error: string | null;
  syncDraft: boolean;
  notifySuccess: boolean;
}

// 统一归并批量保存/恢复后的页面标志位与提示，便于单测直接覆盖并发分支。
export function resolveBrandingBatchState(
  action: 'save' | 'reset',
  result: BrandingBatchResult,
  prevHasLocalEdits: boolean,
  readyAfter: boolean,
  afterInfoError: string | null,
): BrandingBatchStateUpdate {
  if (result.blocked) {
    return {
      hasLocalEdits: prevHasLocalEdits,
      refreshOnlyError: false,
      partialError: false,
      error: result.error,
      syncDraft: false,
      notifySuccess: false,
    };
  }
  if (result.ok) {
    if (!readyAfter) {
      return {
        hasLocalEdits: false,
        refreshOnlyError: true,
        partialError: false,
        error: formatRefreshFailure(action, result.succeeded, afterInfoError || '配置状态尚未就绪'),
        syncDraft: false,
        notifySuccess: false,
      };
    }
    return {
      hasLocalEdits: false,
      refreshOnlyError: false,
      partialError: false,
      error: null,
      syncDraft: true,
      notifySuccess: true,
    };
  }
  const partialError = result.failed !== null;
  const refreshOnlyError = (result.refreshFailed || !readyAfter) && !partialError;
  const hasLocalEdits = action === 'save' || !partialError ? partialError : prevHasLocalEdits;
  const syncDraft = action === 'reset' && partialError && !result.refreshFailed && readyAfter && !prevHasLocalEdits;
  return {
    hasLocalEdits,
    refreshOnlyError,
    partialError,
    error: result.error,
    syncDraft,
    notifySuccess: false,
  };
}

export function resolveBrandingRetryState(
  flags: BrandingDraftFlags,
  readyAfter: boolean,
): { nextFlags: BrandingDraftFlags; syncDraft: boolean; clearError: boolean } {
  if (readyAfter && !flags.partialError && (!flags.hasLocalEdits || flags.refreshOnlyError)) {
    return {
      nextFlags: { hasLocalEdits: false, refreshOnlyError: false, partialError: false },
      syncDraft: true,
      clearError: true,
    };
  }
  return { nextFlags: flags, syncDraft: false, clearError: false };
}

export async function applyBrandingBatch({
  action,
  targetFields,
  draft,
  canWrite,
  put,
  remove,
  refresh,
  formatErr,
}: BrandingBatchOptions): Promise<BrandingBatchResult> {
  if (!canWrite) {
    return {
      ok: false,
      blocked: true,
      succeeded: [],
      failed: null,
      pending: [...targetFields],
      refreshFailed: false,
      error: '配置尚未成功读取，已禁止保存和恢复默认。请先重试读取。',
    };
  }
  if (targetFields.length === 0) {
    return {
      ok: true,
      blocked: false,
      succeeded: [],
      failed: null,
      pending: [],
      refreshFailed: false,
      error: null,
    };
  }

  const succeeded: Field[] = [];
  let failed: Field | null = null;
  let pending: Field[] = [];
  let writeReason = '';

  for (let index = 0; index < targetFields.length; index += 1) {
    const field = targetFields[index];
    try {
      if (action === 'save') {
        const value = draft[field].trim();
        if (value) {
          await put(field, value);
        } else {
          await remove(field);
        }
      } else {
        await remove(field);
      }
      succeeded.push(field);
    } catch (reason) {
      failed = field;
      pending = targetFields.slice(index + 1);
      writeReason = formatErr(reason);
      break;
    }
  }

  let refreshFailed = false;
  let refreshReason = '';
  try {
    await refresh();
  } catch (reason) {
    refreshFailed = true;
    refreshReason = formatErr(reason);
  }

  if (failed !== null) {
    const detail = formatPartialError(action, succeeded, failed, pending, writeReason);
    return {
      ok: false,
      blocked: false,
      succeeded,
      failed,
      pending,
      refreshFailed,
      error: refreshFailed
        ? `${detail}重新读取最新状态也失败（${refreshReason}），请先点击「重试」确认当前配置。`
        : detail,
    };
  }

  if (refreshFailed) {
    return {
      ok: false,
      blocked: false,
      succeeded,
      failed: null,
      pending: [],
      refreshFailed: true,
      error: formatRefreshFailure(action, succeeded, refreshReason),
    };
  }

  return {
    ok: true,
    blocked: false,
    succeeded,
    failed: null,
    pending: [],
    refreshFailed: false,
    error: null,
  };
}
