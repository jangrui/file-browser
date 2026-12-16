import { useState } from 'react';
import { Alert, Button, Card, Divider, Form, Input, Space, Typography } from 'antd';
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
      <section className="login-intro">
        <div className="login-brand">
          <BrandMark branding={brand} variant="login" />
          <div>
            <strong>{brandName}</strong>
            <span>文件空间</span>
          </div>
        </div>
        <div className="login-copy">
          <p className="login-kicker">FILE WORKSPACE</p>
          <h1>让文件<br />有序流动。</h1>
          <p>统一访问个人目录、用户组共享、公共目录和数据集挂载，连接协作与长期保存。</p>
        </div>
        <div className="login-meta">
          <span>{info?.version ? `服务版本 ${info.version}` : '文件服务'}</span>
          <span>{brand?.footer || '个人文件 · 用户组共享 · 公共目录'}</span>
        </div>
      </section>

      <section className="login-panel">
        <div className="login-theme-corner">
          <ThemeSwitcher showLabel />
        </div>
        <Card bordered={false} className="login-card">
          <div className="login-card-heading">
            <div>
              <Typography.Title level={2}>登录工作台</Typography.Title>
              <Typography.Paragraph>
                {oidcProviders.length ? '使用单点登录，或输入账号继续。' : '使用账号继续。'}
              </Typography.Paragraph>
            </div>
            <AppIcon name="account" size={26} className="login-shield" />
          </div>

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
                prefix={<AppIcon name="user" size="sm" />}
                placeholder="账号"
                autoComplete="username"
                autoFocus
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
          <div className="login-footnote">
            <span>连续失败会触发安全限制</span>
            <span>{info?.auth?.password_min_length ? `密码至少 ${info.auth.password_min_length} 位` : '密码规则以服务端为准'}</span>
          </div>
        </Card>
        <Space className="login-legal" split={<span>·</span>}>
          <span>{brandName}</span>
          <span>自托管文件服务</span>
        </Space>
      </section>
    </main>
  );
}
