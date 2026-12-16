import { useEffect, useMemo, useState } from 'react';
import type { ReactNode } from 'react';
import { App as AntApp, ConfigProvider, theme as antdTheme } from 'antd';
import zhCN from 'antd/locale/zh_CN';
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

export function ThemeProvider({ children }: { children: ReactNode }) {
  const resolvedTheme = useResolvedTheme();
  const reducedMotion = usePreferences((state) => state.reducedMotion);
  const brandingColor = useSession((state) => state.info?.branding?.primary_color);
  const customPrimary = validHexColor(brandingColor);
  const isDark = resolvedTheme === 'dark';

  useEffect(() => {
    const root = document.documentElement;
    root.dataset.theme = resolvedTheme;
    root.style.colorScheme = resolvedTheme;
    if (reducedMotion) root.dataset.reducedMotion = 'true';
    else delete root.dataset.reducedMotion;

    const metaTheme = document.querySelector('meta[name="theme-color"]');
    if (metaTheme) {
      metaTheme.setAttribute('content', isDark ? '#0e1618' : '#f3f6f5');
    }

    if (customPrimary) {
      root.style.setProperty('--fb-primary', customPrimary);
    } else {
      root.style.removeProperty('--fb-primary');
    }
  }, [customPrimary, isDark, reducedMotion, resolvedTheme]);

  const themeConfig = useMemo(() => {
    const primary = customPrimary || (isDark ? '#348b82' : '#256a63');
    return {
      cssVar: true,
      algorithm: isDark ? antdTheme.darkAlgorithm : antdTheme.defaultAlgorithm,
      token: {
        colorPrimary: primary,
        colorInfo: isDark ? '#5aa3bb' : '#2f6476',
        colorSuccess: isDark ? '#52a684' : '#39705b',
        colorWarning: isDark ? '#d89b44' : '#a66b20',
        colorError: isDark ? '#d96b6b' : '#a94545',
        colorText: isDark ? '#e6eff0' : '#1c2a31',
        colorTextSecondary: isDark ? '#8b9da1' : '#68757d',
        colorBorder: isDark ? '#253438' : '#dde3e6',
        colorBgBase: isDark ? '#0e1618' : '#ffffff',
        colorBgLayout: isDark ? '#0e1618' : '#f3f6f5',
        colorBgContainer: isDark ? '#141f22' : '#ffffff',
        colorBgElevated: isDark ? '#19262a' : '#ffffff',
        borderRadius: 8,
        borderRadiusLG: 10,
        fontFamily: "'Inter', 'PingFang SC', 'Microsoft YaHei', 'Noto Sans CJK SC', system-ui, -apple-system, sans-serif",
        controlHeight: 36,
        boxShadowSecondary: isDark ? '0 16px 40px rgba(0, 0, 0, 0.45)' : '0 14px 36px rgba(21, 38, 44, 0.12)',
        motion: !reducedMotion,
      },
      components: {
        Button: { fontWeight: 500 },
        Table: {
          headerBg: isDark ? '#182427' : '#f6f8f8',
          headerColor: isDark ? '#8b9da1' : '#526069',
          rowHoverBg: isDark ? '#1e2d31' : '#f1f6f4',
        },
        Modal: { titleFontSize: 17 },
        Drawer: { colorBgElevated: isDark ? '#141f22' : '#fbfcfc' },
      },
    };
  }, [customPrimary, isDark, reducedMotion]);

  return (
    <ConfigProvider locale={zhCN} theme={themeConfig}>
      <AntApp>{children}</AntApp>
    </ConfigProvider>
  );
}
