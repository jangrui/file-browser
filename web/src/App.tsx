import { lazy, Suspense, useEffect } from 'react';
import { Navigate, Route, Routes, useLocation } from 'react-router-dom';
import { Button, Result, Spin } from 'antd';
import AppShell from './components/AppShell';
import LoginPage from './components/LoginPage';
import { AppIcon } from './components/ui/AppIcon';
import { useSession } from './store/session';

const FilesPage = lazy(() => import('./pages/FilesPage'));
const SharesPage = lazy(() => import('./pages/SharesPage'));
const TrashPage = lazy(() => import('./pages/TrashPage'));
const AccountPage = lazy(() => import('./pages/AccountPage'));
const AdminPage = lazy(() => import('./pages/AdminPage'));
const PublicSharePage = lazy(() => import('./pages/PublicSharePage'));

function PageFallback() {
  return <div className="app-loading"><Spin size="large" /><span>正在载入工作台</span></div>;
}

function ProtectedShell() {
  const { status, error, bootstrap, me } = useSession();
  if (status === 'loading') {
    return <div className="app-loading"><Spin size="large" /><span>正在确认登录状态</span></div>;
  }
  if (status === 'error') {
    return (
      <div className="fatal-state">
        <Result
          status="500"
          title="无法进入工作台"
          subTitle={`${error || '登录状态和系统信息均未确认'}。前端不会以模拟状态继续。`}
          extra={<Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => void bootstrap()}>重新连接</Button>}
        />
      </div>
    );
  }
  if (status === 'anonymous' || !me) return <Navigate to="/login" replace />;
  return <AppShell />;
}

export default function App() {
  const location = useLocation();
  const bootstrap = useSession((state) => state.bootstrap);
  const isPublicShare = location.pathname.startsWith('/s/');

  useEffect(() => {
    if (!isPublicShare) void bootstrap();
  }, [bootstrap, isPublicShare]);

  return (
    <Routes>
      <Route
        path="/s/:token"
        element={<Suspense fallback={<PageFallback />}><PublicSharePage /></Suspense>}
      />
      <Route path="/login" element={<LoginPage />} />
      <Route path="/*" element={<ProtectedShell />}>
        <Route index element={<Navigate to="/files" replace />} />
        <Route path="files" element={<Suspense fallback={<PageFallback />}><FilesPage /></Suspense>} />
        <Route path="shares" element={<Suspense fallback={<PageFallback />}><SharesPage /></Suspense>} />
        <Route path="trash" element={<Suspense fallback={<PageFallback />}><TrashPage /></Suspense>} />
        <Route path="account" element={<Suspense fallback={<PageFallback />}><AccountPage /></Suspense>} />
        <Route path="admin" element={<Suspense fallback={<PageFallback />}><AdminPage /></Suspense>} />
        <Route path="admin/:section" element={<Suspense fallback={<PageFallback />}><AdminPage /></Suspense>} />
        <Route path="*" element={<Navigate to="/files" replace />} />
      </Route>
    </Routes>
  );
}
