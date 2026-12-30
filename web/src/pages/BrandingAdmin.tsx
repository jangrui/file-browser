import { useEffect, useRef, useState } from 'react';
import { Alert, App as AntApp, Button, Checkbox, ConfigProvider, Form, Input, Segmented, Space, Spin, Switch } from 'antd';
import { api } from '../api/client';
import { BrandMark } from '../components/ui/BrandMark';
import { formatError, useFeedback } from '../hooks/useFeedback';
import { useSession } from '../store/session';
import { primaryPalette, useResolvedTheme } from '../theme/ThemeProvider';
import {
  APPEARANCE_FIELDS,
  BRAND_FIELDS,
  applyBrandingBatch,
  canWriteBranding,
  formatRefreshFailure,
  getChangedFields,
  toDraft,
  type Draft,
  type Field,
} from './brandingDraft';
import '../styles/pages-branding.css';

const COLORS = [
  { value: '', label: '中性黑', swatch: '#262626' },
  { value: '#256a63', label: '青绿', swatch: '#256a63' },
  { value: '#1f5fa8', label: '深蓝', swatch: '#1f5fa8' },
  { value: '#6a4c93', label: '紫', swatch: '#6a4c93' },
];

const HEX = /^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/;

// 保存走现有的管理员设置接口；清空的项删除设置键，回到部署配置的默认值。
function useBrandingDraft(fields: Field[]) {
  const feedback = useFeedback();
  const info = useSession((state) => state.info);
  const infoStatus = useSession((state) => state.infoStatus);
  const infoError = useSession((state) => state.infoError);
  const refreshInfo = useSession((state) => state.refreshInfo);
  const branding = info?.branding;
  const ready = canWriteBranding(infoStatus, info);
  const infoLoading = infoStatus === 'loading' || infoStatus === 'idle';
  const [draft, setDraft] = useState<Draft>(() => toDraft(branding));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const hasLocalEditsRef = useRef(false);
  const refreshOnlyErrorRef = useRef(false);
  const partialErrorRef = useRef(false);

  useEffect(() => {
    if (infoStatus === 'idle') {
      void refreshInfo().catch(() => undefined);
    }
  }, [infoStatus, refreshInfo]);

  useEffect(() => {
    if (ready && !hasLocalEditsRef.current) {
      setDraft(toDraft(branding));
      if (refreshOnlyErrorRef.current && !partialErrorRef.current) {
        refreshOnlyErrorRef.current = false;
        setError(null);
      }
    }
  }, [branding, ready]);

  const saved = toDraft(branding);
  const changed = getChangedFields(draft, saved, fields);

  const put = (field: Field, value: string) =>
    api.raw('/admin/settings', { method: 'PUT', body: { key: `branding.${field}`, value, secret: false } });
  const remove = (field: Field) =>
    api.raw(`/admin/settings/branding.${field}`, { method: 'DELETE', query: { key: `branding.${field}` } });

  async function retry() {
    try {
      await refreshInfo();
      const latest = useSession.getState();
      if (!canWriteBranding(latest.infoStatus, latest.info)) return;
      const latestBranding = latest.info?.branding;
      if (!partialErrorRef.current && (!hasLocalEditsRef.current || refreshOnlyErrorRef.current)) {
        hasLocalEditsRef.current = false;
        refreshOnlyErrorRef.current = false;
        setDraft(toDraft(latestBranding));
        setError(null);
      }
    } catch {
      // 失败原因已写入 session.infoError，由错误提示栏展示。
    }
  }

  async function run(action: 'save' | 'reset', targetFields: Field[], done: string) {
    const latest = useSession.getState();
    setSaving(true);
    setError(null);
    partialErrorRef.current = false;
    refreshOnlyErrorRef.current = false;
    try {
      const result = await applyBrandingBatch({
        action,
        targetFields,
        draft,
        canWrite: canWriteBranding(latest.infoStatus, latest.info),
        put,
        remove,
        refresh: refreshInfo,
        formatErr: formatError,
      });
      if (result.blocked) {
        setError(result.error);
        return;
      }
      const after = useSession.getState();
      const readyAfter = canWriteBranding(after.infoStatus, after.info);
      if (result.ok) {
        if (!readyAfter) {
          refreshOnlyErrorRef.current = true;
          setError(formatRefreshFailure(action, result.succeeded, after.infoError || '配置状态尚未就绪'));
          return;
        }
        hasLocalEditsRef.current = false;
        setDraft(toDraft(after.info?.branding));
        feedback.success(done);
        return;
      }
      if (action === 'save') {
        hasLocalEditsRef.current = result.failed !== null;
      } else if (result.failed !== null && !result.refreshFailed && readyAfter && !hasLocalEditsRef.current) {
        setDraft(toDraft(after.info?.branding));
      }
      partialErrorRef.current = result.failed !== null;
      refreshOnlyErrorRef.current = (result.refreshFailed || !readyAfter) && result.failed === null;
      setError(result.error);
    } finally {
      setSaving(false);
    }
  }

  return {
    draft,
    ready,
    infoStatus,
    infoLoading,
    infoError,
    saving,
    blocked: !ready || saving,
    error,
    dirty: changed.length > 0,
    retry,
    set: (field: Field, value: string) => {
      hasLocalEditsRef.current = true;
      setDraft((current) => ({ ...current, [field]: value }));
    },
    revert: () => {
      hasLocalEditsRef.current = false;
      partialErrorRef.current = false;
      refreshOnlyErrorRef.current = false;
      setDraft(saved);
      setError(null);
    },
    save: () => run('save', changed, '已保存'),
    reset: () => run('reset', fields, '已恢复默认'),
  };
}

function StatusAlerts({ state }: { state: ReturnType<typeof useBrandingDraft> }) {
  return (
    <>
      {!state.ready && state.infoStatus === 'error' ? (
        <Alert
          type="error"
          showIcon
          message="配置读取失败"
          description={state.infoError || '无法读取当前配置，已禁用保存和恢复默认。'}
          action={<Button size="small" loading={state.infoLoading} onClick={() => void state.retry()}>重试</Button>}
        />
      ) : null}
      {state.error ? <Alert type="error" showIcon message={state.error} /> : null}
    </>
  );
}

function Actions({ state, invalid }: { state: ReturnType<typeof useBrandingDraft>; invalid?: boolean }) {
  const { modal } = AntApp.useApp();
  const confirmReset = () => {
    if (state.blocked) return;
    modal.confirm({
      title: '恢复本页默认设置？',
      content: '本页已保存的设置会被清除，回到部署配置的默认值。',
      okText: '恢复默认',
      cancelText: '取消',
      onOk: state.reset,
    });
  };

  return (
    <Space wrap className="branding-actions">
      <Button type="primary" loading={state.saving} disabled={!state.ready || !state.dirty || invalid} onClick={() => void state.save()}>
        保存
      </Button>
      <Button disabled={state.blocked || !state.dirty} onClick={state.revert}>撤销修改</Button>
      <Button type="text" disabled={state.blocked} onClick={confirmReset}>恢复默认</Button>
    </Space>
  );
}

export function AppearancePanel() {
  const state = useBrandingDraft(APPEARANCE_FIELDS);
  const { draft, blocked } = state;
  const invalid = Boolean(draft.primary_color) && !HEX.test(draft.primary_color);
  const isDark = useResolvedTheme() === 'dark';
  // 预览与实际生效用同一套推导；空值显示当前主题的默认主色。
  const palette = primaryPalette(invalid ? '' : draft.primary_color, isDark);
  const primary = palette?.primary ?? (isDark ? '#ededec' : '#262626');
  const onPrimary = palette?.['text-on-primary'] ?? (isDark ? '#171717' : '#ffffff');
  const linkColor = palette?.['primary-text'] ?? primary;

  return (
    <div className="branding-page">
      <header>
        <h2>外观</h2>
        <p>全站的主色和默认主题。用户自己选过主题后，以自己的选择为准。</p>
      </header>
      <StatusAlerts state={state} />
      <Spin spinning={state.infoLoading && !state.ready} tip="读取中">
        <div className="branding-layout">
          <Form layout="vertical" disabled={blocked}>
            <Form.Item label="主色">
              <div className="color-options" role="radiogroup" aria-label="主色">
                {COLORS.map((color) => (
                  <button
                    key={color.label}
                    type="button"
                    role="radio"
                    disabled={blocked}
                    aria-checked={draft.primary_color === color.value}
                    onClick={() => state.set('primary_color', color.value)}
                  >
                    <span style={{ background: color.swatch }} />
                    {color.label}
                  </button>
                ))}
              </div>
            </Form.Item>
            <Form.Item
              label="自定义色值"
              validateStatus={invalid ? 'error' : undefined}
              help={invalid ? '请输入 #RGB 或 #RRGGBB' : '过深的颜色在深色主题下会改用默认主色'}
            >
              <Input value={draft.primary_color} placeholder="#262626" onChange={(event) => state.set('primary_color', event.target.value)} />
            </Form.Item>
            <Form.Item label="默认主题">
              <Segmented
                disabled={blocked}
                value={draft.default_theme || 'system'}
                onChange={(value) => state.set('default_theme', value === 'system' ? '' : String(value))}
                options={[
                  { value: 'system', label: '跟随系统' },
                  { value: 'light', label: '浅色' },
                  { value: 'dark', label: '深色' },
                ]}
              />
            </Form.Item>
            <Actions state={state} invalid={invalid} />
          </Form>
          <section className="branding-preview" aria-label="实时预览">
            <span className="branding-preview-label">实时预览</span>
            <ConfigProvider theme={{
              token: { colorPrimary: primary, colorLink: linkColor },
              components: { Button: { primaryColor: onPrimary, colorPrimaryHover: palette?.['primary-hover'] ?? primary } },
            }}
            >
              <div className="appearance-sample">
                <Space wrap>
                  <Button type="primary">主要操作</Button>
                  <Button>次要操作</Button>
                  <Button type="link">文字链接</Button>
                </Space>
                <Space wrap>
                  <Checkbox checked>已选中</Checkbox>
                  <Switch checked aria-label="开关示例" />
                </Space>
                <Input placeholder="输入框" aria-label="输入框示例" />
              </div>
            </ConfigProvider>
          </section>
        </div>
      </Spin>
    </div>
  );
}

export function BrandingPanel() {
  const state = useBrandingDraft(BRAND_FIELDS);
  const { draft, blocked } = state;
  const text = (field: Field, label: string, placeholder: string, maxLength = 80) => (
    <Form.Item label={label} htmlFor={`brand-${field}`}>
      <Input
        id={`brand-${field}`}
        value={draft[field]}
        placeholder={placeholder}
        maxLength={maxLength}
        onChange={(event) => state.set(field, event.target.value)}
      />
    </Form.Item>
  );

  return (
    <div className="branding-page">
      <header>
        <h2>品牌</h2>
        <p>名称、标识和登录页文字。留空使用默认值。</p>
      </header>
      <StatusAlerts state={state} />
      <Spin spinning={state.infoLoading && !state.ready} tip="读取中">
        <div className="branding-layout">
          <Form layout="vertical" disabled={blocked}>
            {text('name', '平台名称', '文件工作台', 40)}
            {text('subtitle', '副标题', '自托管文件空间', 60)}
            {text('logo_url', 'Logo 地址', 'https://… 或 /logo.png', 500)}
            {text('favicon_url', '网页图标地址', 'https://… 或 /favicon.ico', 500)}
            {text('login_title', '登录页标题', '登录工作台', 40)}
            {text('login_description', '登录页说明', '使用平台账号登录。', 120)}
            {text('login_notice', '登录公告', '无公告', 300)}
            {text('footer', '页脚', '无页脚', 200)}
            <Actions state={state} />
          </Form>
          <section className="branding-preview" aria-label="实时预览">
            <span className="branding-preview-label">实时预览</span>
            <div className="brand-sample">
              <div className="brand-sample-head">
                <BrandMark key={draft.logo_url} branding={draft} variant="login" />
                <div>
                  <strong>{draft.name || '文件工作台'}</strong>
                  <small>{draft.subtitle || '自托管文件空间'}</small>
                </div>
              </div>
              <div className="brand-sample-card">
                <h3>{draft.login_title || '登录工作台'}</h3>
                <p>{draft.login_description || '使用平台账号登录。'}</p>
                {draft.login_notice ? <Alert type="info" showIcon message={draft.login_notice} /> : null}
                <Input placeholder="账号" aria-label="账号示例" readOnly tabIndex={-1} />
                <Button type="primary" block tabIndex={-1}>进入工作台</Button>
              </div>
              {draft.footer ? <footer>{draft.footer}</footer> : null}
            </div>
          </section>
        </div>
      </Spin>
    </div>
  );
}
