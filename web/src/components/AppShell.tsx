import { useEffect } from 'react';
import type { CSSProperties } from 'react';
import { Avatar, Badge, Button, Dropdown, Space, Tag } from 'antd';
import type { MenuProps } from 'antd';
import { Outlet, useNavigate } from 'react-router-dom';
import { api } from '../api/client';
import { useFeedback } from '../hooks/useFeedback';
import { useMounts } from '../store/mounts';
import { SIDEBAR_COLLAPSED_WIDTH, usePreferences } from '../store/preferences';
import { useSession } from '../store/session';
import { useTransfers } from '../store/transfers';
import { useUiStore } from '../store/ui';
import Sidebar, { MobileSidebar } from './Sidebar';
import TransferPanel from './TransferPanel';
import { WorkspaceDndProvider } from './dnd/WorkspaceDndProvider';
import { AppIcon } from './ui/AppIcon';
import { ShortcutsModal } from './ui/ShortcutsModal';
import { ThemeSwitcher } from './ui/ThemeSwitcher';

export default function AppShell() {
  const navigate = useNavigate();
  const feedback = useFeedback();
  const { me, info, setAnonymous } = useSession();
  const loadMounts = useMounts((state) => state.load);
  const resetMounts = useMounts((state) => state.reset);
  const transferItems = useTransfers((state) => state.items);
  const setTransferOpen = useTransfers((state) => state.setOpen);
  const setShortcutsOpen = useUiStore((state) => state.setShortcutsOpen);
  const mobileNavOpen = useUiStore((state) => state.mobileNavOpen);
  const setMobileNavOpen = useUiStore((state) => state.setMobileNavOpen);
  const sidebarWidth = usePreferences((state) => state.sidebarWidth);
  const sidebarCollapsed = usePreferences((state) => state.sidebarCollapsed);

  const activeTransferCount = transferItems.filter((item) => ['pending', 'running', 'paused'].includes(item.status)).length;
  const shellStyle = {
    '--sidebar-user-width': `${sidebarCollapsed ? SIDEBAR_COLLAPSED_WIDTH : sidebarWidth}px`,
  } as CSSProperties;

  useEffect(() => {
    void loadMounts();
  }, [loadMounts]);

  async function logout() {
    try {
      await api.logout();
      resetMounts();
      setAnonymous();
      navigate('/login', { replace: true });
    } catch (reason) {
      feedback.error(reason, '退出登录失败');
    }
  }

  const menu: MenuProps['items'] = [
    {
      key: 'account',
      icon: <AppIcon name="user" size="sm" />,
      label: '账号与安全',
      onClick: () => navigate('/account'),
    },
    ...(me?.user?.role === 'admin'
      ? [{
        key: 'admin',
        icon: <AppIcon name="settings" size="sm" />,
        label: '系统管理',
        onClick: () => navigate('/admin'),
      }]
      : []),
    { type: 'divider' as const },
    {
      key: 'logout',
      icon: <AppIcon name="logout" size="sm" />,
      label: '退出登录',
      onClick: () => void logout(),
    },
  ];

  const brandName = info?.branding?.name || '文件工作台';

  return (
    <WorkspaceDndProvider>
      <div className="app-shell" style={shellStyle}>
        <a className="skip-link" href="#main-content">跳到主要内容</a>
        <Sidebar />
        <MobileSidebar open={mobileNavOpen} onClose={() => setMobileNavOpen(false)} />
        <div className="app-workspace">
          <header className="app-topbar">
            <div className="topbar-left">
              <Button
                className="mobile-menu"
                type="text"
                icon={<AppIcon name="menu" size="md" />}
                aria-label="打开存储空间导航"
                onClick={() => setMobileNavOpen(true)}
              />
              <div className="topbar-context">
                <span>文件管理</span>
                <strong>{brandName}</strong>
              </div>
            </div>
            <Space size={6} className="topbar-actions">
              <Tag className="environment-tag" bordered={false}>企业工作区</Tag>
              <Button
                type="text"
                icon={<AppIcon name="cloudUpload" size="md" />}
                onClick={() => setTransferOpen(true)}
                className="desktop-action"
              >
                传输任务
                {activeTransferCount ? <Badge count={activeTransferCount} size="small" style={{ marginLeft: 6 }} /> : null}
              </Button>
              <ThemeSwitcher />
              <Button
                type="text"
                icon={<AppIcon name="help" size="md" />}
                aria-label="查看键盘快捷键"
                onClick={() => setShortcutsOpen(true)}
              />
              <Dropdown menu={{ items: menu }} trigger={['click']} placement="bottomRight">
                <button type="button" className="profile-button" aria-label="打开账号菜单">
                  <Avatar size={28}>{(me?.user?.display_name || me?.user?.username || 'U').slice(0, 1)}</Avatar>
                  <span>{me?.user?.display_name || me?.user?.username}</span>
                </button>
              </Dropdown>
            </Space>
          </header>
          <main className="app-main" id="main-content">
            <Outlet />
          </main>
        </div>
        <TransferPanel />
        <ShortcutsModal />
      </div>
    </WorkspaceDndProvider>
  );
}
