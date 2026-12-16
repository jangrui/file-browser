import { useEffect, useMemo, useRef, useState } from 'react';
import {
  Alert,
  Breadcrumb,
  Button,
  Card,
  Empty,
  Form,
  Input,
  Pagination,
  Result,
  Space,
  Spin,
  Table,
  Tag,
  Typography,
} from 'antd';
import type { TableColumnsType } from 'antd';
import { useParams } from 'react-router-dom';
import { expectList, safeErrorMessage } from '../api/client';
import { publicShareApi } from '../api/publicShare';
import FileIcon from '../components/FileIcon';
import { AppIcon } from '../components/ui/AppIcon';
import { BrandMark } from '../components/ui/BrandMark';
import { ThemeSwitcher } from '../components/ui/ThemeSwitcher';
import { formatError, useFeedback } from '../hooks/useFeedback';
import type { FileInfo } from '../types';
import { formatBytes, formatDate, normalizePath, pathParts } from '../utils';

interface AccessForm {
  password?: string;
  email?: string;
  code?: string;
}

interface ShareInfoExtended {
  name?: string;
  id?: string;
  path?: string;
  is_dir?: boolean;
  mode?: 'read_only' | 'upload' | 'read_write';
  expires_at?: string | null;
  remaining_downloads?: number;
  requires_password?: boolean;
  requires_otp?: boolean;
  emails?: string[];
  authenticated?: boolean;
  ip_allowed?: boolean;
  email?: string;
}

const modeLabel: Record<string, string> = {
  read_only: '只读分享',
  upload: '允许上传',
  read_write: '可读写分享',
};

function publicFile(file: FileInfo): FileInfo {
  return {
    ...file,
    path: normalizePath(file.path || file.name || '/'),
  };
}

export default function PublicSharePage() {
  const { token = '' } = useParams();
  const feedback = useFeedback();
  const [form] = Form.useForm<AccessForm>();
  const [info, setInfo] = useState<ShareInfoExtended | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [path, setPath] = useState('/');
  const [items, setItems] = useState<FileInfo[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [listLoading, setListLoading] = useState(false);
  const [listError, setListError] = useState<string | null>(null);
  const [otpSending, setOtpSending] = useState(false);
  const [otpSent, setOtpSent] = useState(false);
  const [authing, setAuthing] = useState(false);
  const [authError, setAuthError] = useState<string | null>(null);
  const [uploading, setUploading] = useState(false);
  const uploadRef = useRef<HTMLInputElement>(null);

  const authenticated = info?.authenticated === true;
  const sharedFile = info && info.is_dir === false;
  const canUpload = Boolean(info?.is_dir && ['upload', 'read_write'].includes(String(info.mode)));
  const needsEmail = info?.requires_otp === true;
  const needsPassword = info?.requires_password === true;

  useEffect(() => {
    let active = true;
    async function loadInfo() {
      setLoading(true);
      try {
        const result = (await publicShareApi.info(token)) as ShareInfoExtended;
        if (!result || typeof result !== 'object') throw new Error('无法读取分享信息，请检查链接是否有效');
        if (!active) return;
        setInfo(result);
        setError(null);
      } catch (reason) {
        if (active) setError(formatError(reason));
      } finally {
        if (active) setLoading(false);
      }
    }
    void loadInfo();
    return () => {
      active = false;
    };
  }, [token]);

  useEffect(() => {
    if (!authenticated || sharedFile) return;
    let active = true;
    async function loadList() {
      setListLoading(true);
      try {
        const result = await publicShareApi.list(token, { path, page, page_size: pageSize });
        const list = expectList<FileInfo>(result, '/s/{token}/list');
        if (!active) return;
        setItems(list.items.map(publicFile));
        setTotal(list.total);
        setListError(null);
      } catch (reason) {
        if (active) setListError(formatError(reason));
      } finally {
        if (active) setListLoading(false);
      }
    }
    void loadList();
    return () => {
      active = false;
    };
  }, [authenticated, page, pageSize, path, sharedFile, token]);

  async function sendOtp() {
    let values: AccessForm;
    try {
      values = await form.validateFields(['email']);
    } catch {
      return;
    }
    if (!values.email) return;
    setOtpSending(true);
    try {
      await publicShareApi.otp(token, {
        email: values.email,
        password: form.getFieldValue('password') || undefined,
      });
      setOtpSent(true);
      feedback.success('验证码已提交发送，请检查邮箱');
    } catch (reason) {
      setAuthError(formatError(reason));
    } finally {
      setOtpSending(false);
    }
  }

  async function authenticate() {
    let values: AccessForm;
    try {
      values = await form.validateFields();
    } catch {
      return;
    }
    if (needsEmail && !otpSent) {
      setAuthError('请先获取邮箱验证码');
      return;
    }
    setAuthing(true);
    setAuthError(null);
    try {
      await publicShareApi.auth(token, {
        password: values.password || undefined,
        email: needsEmail ? values.email : undefined,
        code: needsEmail ? values.code : undefined,
      });
      const refreshed = (await publicShareApi.info(token)) as ShareInfoExtended;
      setInfo(refreshed);
      setPath('/');
      setPage(1);
    } catch (reason) {
      setAuthError(formatError(reason));
    } finally {
      setAuthing(false);
    }
  }

  function navigate(nextPath: string) {
    setPath(normalizePath(nextPath));
    setPage(1);
  }

  function download(item?: FileInfo) {
    const target = item ? normalizePath(item.path) : '/';
    window.location.assign(publicShareApi.download(token, [target]));
  }

  async function upload(files: FileList | null) {
    if (!files?.length || !canUpload) return;
    setUploading(true);
    const failures: string[] = [];
    for (const file of Array.from(files)) {
      try {
        const body = new FormData();
        body.append('file', file, file.name);
        const response = await fetch(publicShareApi.uploadUrl(token, path), {
          method: 'POST',
          credentials: 'include',
          headers: { 'X-Requested-With': 'XMLHttpRequest' },
          body,
        });
        if (!response.ok) {
          let message = `上传失败（HTTP ${response.status}）`;
          try {
            const payload = (await response.json()) as { error?: { message?: string } };
            if (payload.error?.message) message = payload.error.message;
          } catch {
            // 保持状态码错误
          }
          throw new Error(`${file.name}：${safeErrorMessage(message)}`);
        }
      } catch (reason) {
        failures.push(formatError(reason));
      }
    }
    setUploading(false);
    if (failures.length) {
      feedback.error(new Error(failures.join('；')), '部分文件上传失败');
    } else {
      feedback.success(`已上传 ${files.length} 个文件`);
    }
    setPage(1);
    setListLoading(true);
    try {
      const result = await publicShareApi.list(token, { path, page: 1, page_size: pageSize });
      const list = expectList<FileInfo>(result, '/s/{token}/list');
      setItems(list.items.map(publicFile));
      setTotal(list.total);
      setListError(null);
    } catch (reason) {
      setListError(formatError(reason));
    } finally {
      setListLoading(false);
    }
  }

  function openItem(item: FileInfo) {
    if (item.is_dir) {
      navigate(item.path);
      return;
    }
    download(item);
  }

  const columns: TableColumnsType<FileInfo> = [
    {
      title: '名称',
      dataIndex: 'name',
      ellipsis: true,
      render: (_value, item) => (
        <button type="button" className="file-name-button public-file-name" onClick={() => openItem(item)}>
          <FileIcon file={item} />
          <span>{item.name}</span>
        </button>
      ),
    },
    {
      title: '大小',
      dataIndex: 'size',
      width: 120,
      render: (_value, item) => (item.is_dir ? '—' : formatBytes(item.size)),
    },
    {
      title: '修改时间',
      dataIndex: 'mod_time',
      width: 180,
      render: (value: string) => formatDate(value),
    },
    {
      title: '',
      width: 76,
      align: 'right',
      render: (_value, item) => (item.is_dir ? (
        <Button type="text" icon={<AppIcon name="folderOpen" size="sm" />} aria-label={`打开 ${item.name}`} onClick={() => navigate(item.path)} />
      ) : (
        <Button type="text" icon={<AppIcon name="download" size="sm" />} aria-label={`下载 ${item.name}`} onClick={() => download(item)} />
      )),
    },
  ];

  const crumbs = useMemo(() => pathParts(path), [path]);
  const title = info?.name || '文件分享';

  if (loading) {
    return (
      <main className="public-share-page public-state">
        <Spin size="large" />
        <span>正在验证分享链接</span>
      </main>
    );
  }

  if (error || !info) {
    return (
      <main className="public-share-page public-state">
        <Result
          status="warning"
          title="无法打开这个分享"
          subTitle={error || '分享信息为空。链接可能已失效、过期，或当前网络不在允许范围内。'}
          extra={<Button href="/login">进入文件工作台</Button>}
        />
      </main>
    );
  }

  if (!authenticated) {
    return (
      <main className="public-share-page access-page fb-fade-enter">
        <section className="public-intro">
          <div className="public-brand">
            <BrandMark variant="public" />
            <div>
              <strong>File Browser</strong>
              <small>受控文件分享</small>
            </div>
          </div>
          <div>
            <p className="login-kicker">PROTECTED SHARE</p>
            <h1>{title}</h1>
            <p>该分享要求额外验证。凭据只用于当前链接，不会延长或升级你的账号权限。</p>
          </div>
          <Space wrap>
            <Tag>{modeLabel[String(info.mode)] || info.mode || '访问策略由服务端返回'}</Tag>
            {info.expires_at ? <Tag>有效期至 {formatDate(info.expires_at)}</Tag> : <Tag>未设置到期时间</Tag>}
          </Space>
        </section>

        <Card bordered={false} className="public-access-card">
          <div className="security-panel-head compact-head">
            <div className="security-icon"><AppIcon name="account" size="lg" /></div>
            <div>
              <h2>验证访问权限</h2>
              <p>{needsPassword && needsEmail ? '需要分享密码和邮箱验证码。' : needsPassword ? '请输入分享密码。' : '请使用白名单邮箱完成验证。'}</p>
            </div>
          </div>
          {authError ? <Alert type="error" showIcon message={authError} /> : null}
          <Form form={form} layout="vertical" requiredMark={false} onFinish={() => void authenticate()}>
            {needsPassword ? (
              <Form.Item
                label="分享密码"
                name="password"
                rules={[{ required: true, message: '请输入分享密码' }]}
              >
                <Input.Password prefix={<AppIcon name="lock" size="sm" />} autoComplete="current-password" />
              </Form.Item>
            ) : null}
            {needsEmail ? (
              <>
                <Form.Item
                  label="邮箱"
                  name="email"
                  extra={info.emails?.length ? `仅限：${info.emails.join('、')}` : '请输入分享白名单中的邮箱'}
                  rules={[
                    { required: true, message: '请输入邮箱' },
                    { type: 'email', message: '邮箱格式不正确' },
                  ]}
                >
                  <Input prefix={<AppIcon name="mail" size="sm" />} autoComplete="email" />
                </Form.Item>
                <div className="otp-row">
                  <Form.Item
                    label="邮箱验证码"
                    name="code"
                    rules={[{ required: true, message: '请输入邮箱验证码' }]}
                  >
                    <Input autoComplete="one-time-code" maxLength={8} />
                  </Form.Item>
                  <Button loading={otpSending} onClick={() => void sendOtp()}>
                    {otpSent ? '重新发送' : '获取验证码'}
                  </Button>
                </div>
              </>
            ) : null}
            <Button type="primary" htmlType="submit" block size="large" loading={authing}>
              验证并打开
            </Button>
          </Form>
        </Card>
      </main>
    );
  }

  return (
    <main className="public-share-page fb-fade-enter">
      <header className="public-header">
        <div className="public-brand">
          <BrandMark variant="public" />
          <div>
            <strong>{title}</strong>
            <small>文件分享</small>
          </div>
        </div>
        <Space wrap>
          <Tag color="green">{modeLabel[String(info.mode)] || info.mode || '已验证'}</Tag>
          {typeof info.remaining_downloads === 'number' && info.remaining_downloads >= 0 ? (
            <Tag>剩余下载 {info.remaining_downloads} 次</Tag>
          ) : <Tag>下载次数不限</Tag>}
          <ThemeSwitcher />
          <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => window.location.reload()}>刷新</Button>
        </Space>
      </header>

      <section className="public-workspace">
        {sharedFile ? (
          <Card bordered={false} className="shared-single-file">
            <FileIcon file={{ name: title, path: '/', size: 0, is_dir: false, mod_time: '' }} size={42} />
            <div>
              <h1>{title}</h1>
              <p>可下载此文件，访问次数和有效期由分享设置限制。</p>
            </div>
            <Button type="primary" size="large" icon={<AppIcon name="download" size="md" />} onClick={() => download()}>
              下载文件
            </Button>
          </Card>
        ) : (
          <>
            <div className="public-file-header">
              <Breadcrumb
                items={crumbs.map((part, index) => ({
                  title: index === crumbs.length - 1
                    ? part.label
                    : <button type="button" className="crumb-button" onClick={() => navigate(part.path)}>{part.label}</button>,
                }))}
              />
              <Space wrap>
                {info.expires_at ? <span className="muted">有效期至 {formatDate(info.expires_at)}</span> : null}
                {canUpload ? (
                  <>
                    <input
                      ref={uploadRef}
                      type="file"
                      multiple
                      hidden
                      onChange={(event) => {
                        void upload(event.target.files);
                        event.target.value = '';
                      }}
                    />
                    <Button
                      type="primary"
                      icon={<AppIcon name="cloudUpload" size="md" />}
                      loading={uploading}
                      onClick={() => uploadRef.current?.click()}
                    >
                      上传到当前目录
                    </Button>
                  </>
                ) : null}
              </Space>
            </div>
            {listError ? (
              <Alert
                type="error"
                showIcon
                message="目录读取失败"
                description={listError}
                action={<Button size="small" onClick={() => setPage(1)}>重试</Button>}
              />
            ) : null}
            <Table<FileInfo>
              rowKey={(item) => item.path}
              loading={listLoading}
              columns={columns}
              dataSource={items}
              pagination={false}
              locale={{ emptyText: <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="当前目录为空" /> }}
              onRow={(item) => ({ onDoubleClick: () => openItem(item) })}
              scroll={{ x: 680 }}
            />
            <div className="public-footer">
              <Typography.Text type="secondary">共 {total} 项。目录打包下载暂未开放。</Typography.Text>
              <Pagination
                current={page}
                pageSize={pageSize}
                total={total}
                showSizeChanger
                onChange={(nextPage, nextSize) => {
                  setPage(nextSize !== pageSize ? 1 : nextPage);
                  setPageSize(nextSize);
                }}
              />
            </div>
          </>
        )}
      </section>
    </main>
  );
}
