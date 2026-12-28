import { useEffect, useLayoutEffect, useMemo, useState } from 'react';
import type { ReactNode } from 'react';
import { App as AntApp, ConfigProvider, theme as antdTheme } from 'antd';
import zhCN from 'antd/es/locale/zh_CN';
import { usePreferences } from '../store/preferences';
import { useSession } from '../store/session';

function useSystemDarkMode(): boolean {
  const [systemDark, setSystemDark] = useState(() => {
    if (typeof window === 'undefined' || !window.matchMedia) return false;
    return window.matchMedia('(prefers-color-scheme: dark)').matches;
  });

  useEffect(() => {
    if (typeof window === 'undefined' || !window.matchMedia) return;
    const media = window.matchMedia('(prefers-color-scheme: dark)');
    const onChange = (event: MediaQueryListEvent) => setSystemDark(event.matches);
    media.addEventListener('change', onChange);
    return () => media.removeEventListener('change', onChange);
  }, []);

  return systemDark;
}

function validHexColor(color?: string): string | null {
  if (!color) return null;
  const trimmed = color.trim();
  return /^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/.test(trimmed) ? trimmed : null;
}

export function useResolvedTheme(): 'light' | 'dark' {
  const themeMode = usePreferences((state) => state.themeMode);
  const systemDark = useSystemDarkMode();
  return themeMode === 'dark' || (themeMode === 'system' && systemDark) ? 'dark' : 'light';
}

function readThemeTokens(root: HTMLElement) {
  const styles = getComputedStyle(root);
  const css = (name: string) => styles.getPropertyValue(`--fb-${name}`).trim();

  return {
    token: {
      colorPrimary: css('primary'),
      colorInfo: css('info'),
      colorSuccess: css('success'),
      colorWarning: css('warning'),
      // 不设的话 antd 会从语义色推出偏灰的重底色。
      colorInfoBg: css('info-soft'),
      colorInfoBorder: css('border'),
      colorSuccessBg: css('success-soft'),
      colorWarningBg: css('warning-soft'),
      colorErrorBg: css('danger-soft'),
      colorError: css('danger'),
      colorText: css('text-primary'),
      colorTextSecondary: css('text-muted'),
      colorBorder: css('border'),
      colorTextPlaceholder: css('text-subtle'),
      colorLink: css('primary-text'),
      colorBgBase: css('bg-surface'),
      colorBgLayout: css('bg-canvas'),
      colorBgContainer: css('bg-surface'),
      colorBgElevated: css('bg-surface-elevated'),
      borderRadius: Number.parseInt(css('radius-sm'), 10),
      borderRadiusLG: Number.parseInt(css('radius-md'), 10),
      fontFamily: css('font-sans'),
      fontSize: Number.parseInt(css('text-md'), 10),
      lineHeight: Number.parseInt(css('line-body'), 10) / Number.parseInt(css('text-md'), 10),
      controlHeight: Number.parseInt(css('control-height'), 10),
      boxShadowSecondary: css('shadow-md'),
    },
    components: {
      Button: { fontWeight: Number(css('weight-medium')) },
      Table: {
        headerBg: css('bg-surface-subtle'),
        headerColor: css('text-muted'),
        rowHoverBg: css('bg-surface-hover'),
        borderColor: css('border-subtle'),
        headerSplitColor: 'transparent',
      },
      Modal: { titleFontSize: Number.parseInt(css('text-lg'), 10) },
    },
  };
}

export function ThemeProvider({ children }: { children: ReactNode }) {
  const resolvedTheme = useResolvedTheme();
  const reducedMotion = usePreferences((state) => state.reducedMotion);
  const brandingColor = useSession((state) => state.info?.branding?.primary_color);
  const customPrimary = validHexColor(brandingColor);
  const isDark = resolvedTheme === 'dark';
  const [themeTokens, setThemeTokens] = useState(() => readThemeTokens(document.documentElement));

  useLayoutEffect(() => {
    const root = document.documentElement;
    root.dataset.theme = resolvedTheme;
    root.style.colorScheme = resolvedTheme;
    if (reducedMotion) root.dataset.reducedMotion = 'true';
    else delete root.dataset.reducedMotion;

    if (customPrimary) {
      root.style.setProperty('--fb-primary', customPrimary);
    } else {
      root.style.removeProperty('--fb-primary');
    }

    const nextTokens = readThemeTokens(root);
    document.querySelector('meta[name="theme-color"]')
      ?.setAttribute('content', nextTokens.token.colorBgLayout);
    setThemeTokens(nextTokens);
  }, [customPrimary, reducedMotion, resolvedTheme]);

  const themeConfig = useMemo(() => ({
    cssVar: true,
    algorithm: isDark ? antdTheme.darkAlgorithm : antdTheme.defaultAlgorithm,
    token: { ...themeTokens.token, motion: !reducedMotion },
    components: themeTokens.components,
  }), [isDark, reducedMotion, themeTokens]);

  return (
    <ConfigProvider locale={zhCN} theme={themeConfig}>
      <AntApp>{children}</AntApp>
    </ConfigProvider>
  );
}
