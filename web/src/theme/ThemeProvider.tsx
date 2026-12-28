import { useEffect, useLayoutEffect, useMemo, useState } from 'react';
import type { ReactNode } from 'react';
import { App as AntApp, ConfigProvider, theme as antdTheme } from 'antd';
import zhCN from 'antd/es/locale/zh_CN';
import { usePreferences } from '../store/preferences';
import { useSession } from '../store/session';

type SeedToken = Parameters<typeof antdTheme.defaultAlgorithm>[0];
type MapToken = ReturnType<typeof antdTheme.defaultAlgorithm>;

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

function luminance(hex: string): number {
  const full = hex.length === 4 ? hex.replace(/[0-9a-f]/gi, '$&$&') : hex;
  const [r, g, b] = [1, 3, 5].map((start) => {
    const channel = Number.parseInt(full.slice(start, start + 2), 16) / 255;
    return channel <= 0.04045 ? channel / 12.92 : ((channel + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

// 品牌主色写到根节点；深色底上看不清的深色主色回退到默认值。
export function applyPrimaryColor(root: HTMLElement, color: string | undefined, isDark: boolean) {
  const valid = validHexColor(color);
  const usable = valid && !(isDark && luminance(valid) < 0.08) ? valid : null;
  if (usable) {
    root.style.setProperty('--fb-primary', usable);
    // 按对比度选主色上的文字颜色。
    root.style.setProperty('--fb-text-on-primary', luminance(usable) > 0.3 ? '#171717' : '#ffffff');
  } else {
    root.style.removeProperty('--fb-primary');
    root.style.removeProperty('--fb-text-on-primary');
  }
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
    primaryHover: css('primary-hover'),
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
      Button: { fontWeight: Number(css('weight-medium')), primaryColor: css('text-on-primary') },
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
  const branding = useSession((state) => state.info?.branding);
  const reducedMotion = usePreferences((state) => state.reducedMotion);
  const brandingColor = useSession((state) => state.info?.branding?.primary_color);
  const isDark = resolvedTheme === 'dark';
  const [themeTokens, setThemeTokens] = useState(() => readThemeTokens(document.documentElement));

  useEffect(() => {
    if (branding?.name) document.title = branding.name;
    let icon = document.querySelector<HTMLLinkElement>('link[rel="icon"]');
    if (!branding?.favicon_url) {
      icon?.remove();
      return;
    }
    if (!icon) {
      icon = document.createElement('link');
      icon.rel = 'icon';
      document.head.append(icon);
    }
    icon.href = branding.favicon_url;
  }, [branding?.name, branding?.favicon_url]);

  useLayoutEffect(() => {
    const root = document.documentElement;
    root.dataset.theme = resolvedTheme;
    root.style.colorScheme = resolvedTheme;
    if (reducedMotion) root.dataset.reducedMotion = 'true';
    else delete root.dataset.reducedMotion;

    applyPrimaryColor(root, brandingColor, resolvedTheme === 'dark');

    const nextTokens = readThemeTokens(root);
    document.querySelector('meta[name="theme-color"]')
      ?.setAttribute('content', nextTokens.token.colorBgLayout);
    setThemeTokens(nextTokens);
  }, [brandingColor, reducedMotion, resolvedTheme]);

  const themeConfig = useMemo(() => ({
    cssVar: true,
    // antd 的深色算法会把主色再压暗，这里按令牌原值覆盖回来。
    algorithm: isDark
      ? [antdTheme.darkAlgorithm, (seed: SeedToken, map?: MapToken) => ({
        ...(map as MapToken),
        colorPrimary: seed.colorPrimary,
        colorPrimaryHover: themeTokens.primaryHover,
        colorPrimaryActive: themeTokens.primaryHover,
      })]
      : antdTheme.defaultAlgorithm,
    token: { ...themeTokens.token, motion: !reducedMotion },
    components: themeTokens.components,
  }), [isDark, reducedMotion, themeTokens]);

  return (
    <ConfigProvider locale={zhCN} theme={themeConfig}>
      <AntApp>{children}</AntApp>
    </ConfigProvider>
  );
}
