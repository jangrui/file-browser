import { useEffect } from 'react';
import type { CSSProperties } from 'react';
import { Badge, Button, Dropdown, Space } from 'antd';
import type { MenuProps } from 'antd';
import { NavLink, Outlet, useLocation, useNavigate } from 'react-router-dom';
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
  const location = useLocation();
  const feedback = useFeedback();
  const { info, setAnonymous } = useSession();
  const loadMounts = useMounts((state) => state.load);
  const resetMounts = useMounts((state) => state.reset);
  const transferItems = useTransfers((state) => state.items);
  const setTransferOpen = useTransfers((state) => state.setOpen);
  const setShortcutsOpen = useUiStore((state) => state.setShortcutsOpen);
  const mobileNavOpen = useUiStore((state) => state.mobileNavOpen);
  const setMobileNavOpen = useUiStore((state) => state.setMobileNavOpen);
  const sidebarWidth = usePreferences((state) => state.sidebarWidth);
  const sidebarCollapsed = usePreferences((state) => state.sidebarCollapsed);

  const workspaceActive = location.pathname.startsWith('/admin') || location.pathname.startsWith('/account');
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
              <div className="topbar-context">
                <strong>{brandName}</strong>
              </div>
            </div>
            <Space size={6} className="topbar-actions">
              <Button
                type="text"
                icon={<AppIcon name="cloudUpload" size="md" />}
                onClick={() => setTransferOpen(true)}
                className="topbar-transfer"
                aria-label="传输任务"
              >
                <span className="topbar-transfer-label">传输任务</span>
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
                <Button type="text" icon={<AppIcon name="more" />} aria-label="打开账号菜单" />
              </Dropdown>
            </Space>
          </header>
          <main className="app-main" id="main-content">
            <Outlet />
          </main>
        </div>
        <nav className="mobile-bottom-nav" aria-label="主要导航">
          <NavLink to="/files"><AppIcon name="folder" /><span>文件</span></NavLink>
          <NavLink to="/shares"><AppIcon name="share" /><span>分享</span></NavLink>
          <NavLink to="/trash"><AppIcon name="trash" /><span>回收站</span></NavLink>
          <button
            type="button"
            aria-haspopup="dialog"
            aria-expanded={mobileNavOpen}
            className={workspaceActive ? 'active' : undefined}
            onClick={() => setMobileNavOpen(true)}
          >
            <AppIcon name="menu" /><span>工作区</span>
          </button>
        </nav>
        <TransferPanel />
        <ShortcutsModal />
      </div>
    </WorkspaceDndProvider>
  );
}
