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

function channels(hex: string): number[] {
  const full = hex.length === 4 ? hex.replace(/[0-9a-f]/gi, '$&$&') : hex;
  return [1, 3, 5].map((start) => Number.parseInt(full.slice(start, start + 2), 16));
}

function luminance(hex: string): number {
  const [r, g, b] = channels(hex).map((value) => {
    const channel = value / 255;
    return channel <= 0.04045 ? channel / 12.92 : ((channel + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

// antd 要能解析的色值，所以在这里混色而不是用 color-mix()。
function mix(hex: string, target: 0 | 255, weight: number): string {
  const mixed = channels(hex).map((value) => Math.round(value * (1 - weight) + target * weight));
  return `#${mixed.map((value) => value.toString(16).padStart(2, '0')).join('')}`;
}

// 由品牌主色推出整组主色变量；返回 null 表示沿用默认令牌。
export function primaryPalette(color: string | undefined, isDark: boolean) {
  const valid = validHexColor(color);
  // 深色底上看不清的深色主色回退到默认值。
  if (!valid || (isDark && luminance(valid) < 0.08)) return null;
  const light = luminance(valid) > 0.3;
  const hover = mix(valid, light ? 0 : 255, 0.12);
  // 文字和链接要比按钮底色有更高对比度。
  const text = isDark ? mix(valid, 255, 0.45) : light ? mix(valid, 0, 0.45) : valid;
  return {
    primary: valid,
    'primary-hover': hover,
    'primary-deep': valid,
    'primary-soft': `${mix(valid, 0, 0)}1f`,
    'primary-text': text,
    'primary-ring': text,
    'text-on-primary': light ? '#171717' : '#ffffff',
  };
}

const PRIMARY_VARS = [
  'primary', 'primary-hover', 'primary-deep', 'primary-soft', 'primary-text', 'primary-ring', 'text-on-primary',
] as const;

function applyPrimaryColor(root: HTMLElement, color: string | undefined, isDark: boolean) {
  const palette = primaryPalette(color, isDark);
  for (const name of PRIMARY_VARS) {
    if (palette) root.style.setProperty(`--fb-${name}`, palette[name]);
    else root.style.removeProperty(`--fb-${name}`);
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
      // 默认白色的选中日期文字在浅色主色上看不见。
      DatePicker: { colorTextLightSolid: css('text-on-primary') },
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
