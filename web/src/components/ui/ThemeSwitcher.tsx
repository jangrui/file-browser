import { useState } from 'react';
import { Button, Dropdown, Tooltip } from 'antd';
import type { MenuProps } from 'antd';
import { usePreferences, type ThemeMode } from '../../store/preferences';
import { useResolvedTheme } from '../../theme/ThemeProvider';
import { AppIcon } from './AppIcon';

const modeLabels: Record<ThemeMode, string> = {
  light: '浅色模式',
  dark: '深色模式',
  system: '跟随系统',
};

export function ThemeSwitcher({ showLabel = false }: { showLabel?: boolean }) {
  const themeMode = usePreferences((state) => state.themeMode);
  const setThemeMode = usePreferences((state) => state.setThemeMode);
  const resolvedTheme = useResolvedTheme();
  const [menuOpen, setMenuOpen] = useState(false);

  const items: MenuProps['items'] = [
    {
      key: 'light',
      icon: <AppIcon name="sun" size="sm" />,
      label: '浅色模式',
      onClick: () => {
        setThemeMode('light');
        setMenuOpen(false);
      },
    },
    {
      key: 'dark',
      icon: <AppIcon name="moon" size="sm" />,
      label: '深色模式',
      onClick: () => {
        setThemeMode('dark');
        setMenuOpen(false);
      },
    },
    {
      key: 'system',
      icon: <AppIcon name="system" size="sm" />,
      label: '跟随系统',
      onClick: () => {
        setThemeMode('system');
        setMenuOpen(false);
      },
    },
  ];

  const iconName = themeMode === 'system' ? 'system' : resolvedTheme === 'dark' ? 'moon' : 'sun';

  return (
    <Dropdown
      open={menuOpen}
      onOpenChange={setMenuOpen}
      menu={{ items, selectedKeys: [themeMode] }}
      trigger={['click']}
      placement="bottomRight"
    >
      <Tooltip title={menuOpen ? undefined : `外观主题：${modeLabels[themeMode]}`} placement="left">
        <Button
          type="text"
          icon={<AppIcon name={iconName} size="md" />}
          aria-label={`切换外观主题（当前：${modeLabels[themeMode]}）`}
        >
          {showLabel ? modeLabels[themeMode] : null}
        </Button>
      </Tooltip>
    </Dropdown>
  );
}
