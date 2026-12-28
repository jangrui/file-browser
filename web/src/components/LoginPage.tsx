import { useState } from 'react';
import { Alert, Button, Card, Divider, Form, Input, Typography } from 'antd';
import { Navigate, useNavigate } from 'react-router-dom';
import { ApiError, api } from '../api/client';
import { formatError, useFeedback } from '../hooks/useFeedback';
import { useSession } from '../store/session';
import { AppIcon } from './ui/AppIcon';
import { BrandMark } from './ui/BrandMark';
import { ThemeSwitcher } from './ui/ThemeSwitcher';

interface LoginForm {
  username: string;
  password: string;
  otp?: string;
}

export default function LoginPage() {
  const navigate = useNavigate();
  const feedback = useFeedback();
  const { status, me, info, providers, setAuthenticated } = useSession();
  const [form] = Form.useForm<LoginForm>();
  const [submitting, setSubmitting] = useState(false);
  const [otpRequired, setOtpRequired] = useState(false);
  const [loginError, setLoginError] = useState<string | null>(null);

  if (status === 'authenticated' && me) return <Navigate to="/files" replace />;

  const brand = info?.branding;
  const brandName = brand?.name || '文件工作台';
  const oidcProviders = providers.filter(
    (provider) => provider.type !== 'local' && provider.id !== 'local' && Boolean(provider.login_url),
  );

  async function submit(values: LoginForm) {
    setSubmitting(true);
    setLoginError(null);
    try {
      const result = await api.login(values);
      if (!result || typeof result !== 'object') {
        throw new Error('登录响应无效，请稍后重试');
      }
      const current = await api.me();
      if (!current?.user?.username) {
        throw new Error('无法确认登录状态，请稍后重试');
      }
      setAuthenticated(current);
      feedback.success('登录成功');
      navigate('/files', { replace: true });
    } catch (reason) {
      if (reason instanceof ApiError && reason.code === 'mfa_required') {
        setOtpRequired(true);
        setLoginError('账号需要两步验证，请输入认证器中的 6 位动态验证码或恢复码。');
      } else {
        setLoginError(formatError(reason));
      }
    } finally {
      setSubmitting(false);
    }
  }

  function openProvider(providerId: string) {
    const provider = providers.find((item) => item.id === providerId);
    if (!provider?.login_url) {
      feedback.error(new Error('单点登录入口暂不可用'), '无法进入单点登录');
      return;
    }
    window.location.assign(provider.login_url);
  }

  return (
    <main className="login-page fb-fade-enter">
      <div className="login-theme-corner">
        <ThemeSwitcher showLabel />
      </div>
      <div className="login-panel">
        <div className="login-brand">
          <BrandMark branding={brand} variant="login" />
          <div className="login-brand-text">
            <strong>{brandName}</strong>
            {brand?.subtitle ? <small>{brand.subtitle}</small> : null}
          </div>
        </div>
        <Card className="login-card">
          <header className="login-card-heading">
            <Typography.Title level={1}>{brand?.login_title || '登录工作台'}</Typography.Title>
            <Typography.Paragraph>
              {brand?.login_description || (oidcProviders.length ? '使用单点登录，或输入账号继续。' : '使用平台账号登录。')}
            </Typography.Paragraph>
          </header>

          {loginError ? <Alert type="error" showIcon className="login-alert" message={loginError} /> : null}
          {brand?.login_notice ? <Alert type="info" showIcon className="login-alert" message={brand.login_notice} /> : null}

          {oidcProviders.length ? (
            <>
              <div className="provider-grid">
                {oidcProviders.map((provider) => (
                  <Button
                    key={provider.id}
                    size="large"
                    className="provider-button"
                    disabled={submitting}
                    onClick={() => openProvider(provider.id)}
                  >
                    <span className="provider-name">{provider.name || provider.id}</span>
                    <AppIcon name="arrowRight" size="sm" />
                  </Button>
                ))}
              </div>
              <Divider plain>或使用账号</Divider>
            </>
          ) : null}

          <Form<LoginForm>
            form={form}
            layout="vertical"
            requiredMark={false}
            onFinish={submit}
            autoComplete="on"
            size="large"
          >
            <Form.Item
              label="账号"
              name="username"
              rules={[{ required: true, message: '请输入账号' }]}
            >
              <Input
                // 仅指针设备自动聚焦，避免手机一打开就弹键盘。
                autoFocus={window.matchMedia('(pointer: fine)').matches}
                prefix={<AppIcon name="user" size="sm" />}
                placeholder="账号"
                autoComplete="username"
              />
            </Form.Item>
            <Form.Item
              label="密码"
              name="password"
              rules={[{ required: true, message: '请输入密码' }]}
            >
              <Input.Password
                prefix={<AppIcon name="lock" size="sm" />}
                placeholder="请输入密码"
                autoComplete="current-password"
              />
            </Form.Item>
            {otpRequired ? (
              <Form.Item
                label="两步验证码"
                name="otp"
                rules={[{ required: true, message: '请输入动态验证码' }]}
              >
                <Input
                  autoComplete="one-time-code"
                  maxLength={64}
                  placeholder="认证器 6 位验证码或恢复码"
                />
              </Form.Item>
            ) : null}
            <Button type="primary" htmlType="submit" block size="large" loading={submitting}>
              进入工作台
            </Button>
          </Form>
        </Card>
        {brand?.footer ? <footer className="login-footer">{brand.footer}</footer> : null}
      </div>
    </main>
  );
}
