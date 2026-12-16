import type { ReactNode } from 'react';
import { Alert, Button, Empty, Result, Spin } from 'antd';
import { formatError } from '../hooks/useFeedback';
import { AppIcon } from './ui/AppIcon';

export function LoadingBlock({ text = '正在加载' }: { text?: string }) {
  return (
    <div className="loading-block" role="status" aria-live="polite">
      <Spin />
      <span>{text}</span>
    </div>
  );
}

export function ErrorBlock({
  error,
  title = '数据加载失败',
  onRetry,
  compact = false,
}: {
  error: unknown;
  title?: string;
  onRetry?: () => void;
  compact?: boolean;
}) {
  if (compact) {
    return (
      <Alert
        type="error"
        showIcon
        message={title}
        description={formatError(error)}
        action={onRetry ? <Button size="small" icon={<AppIcon name="refresh" size="sm" />} onClick={onRetry}>重试</Button> : undefined}
      />
    );
  }
  return (
    <Result
      status="error"
      title={title}
      subTitle={formatError(error)}
      extra={onRetry ? <Button icon={<AppIcon name="refresh" size="sm" />} onClick={onRetry}>重新加载</Button> : undefined}
    />
  );
}

export function EmptyBlock({ description = '这里还没有内容', action }: { description?: string; action?: ReactNode }) {
  return (
    <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={description}>
      {action}
    </Empty>
  );
}

export function PageHeading({
  eyebrow,
  title,
  description,
  actions,
  level = 'page',
}: {
  eyebrow?: string;
  title: string;
  description?: string;
  actions?: ReactNode;
  level?: 'page' | 'section';
}) {
  return (
    <header className="page-heading">
      <div>
        {eyebrow ? <div className="page-eyebrow">{eyebrow}</div> : null}
        {level === 'section' ? <h2>{title}</h2> : <h1>{title}</h1>}
        {description ? <p>{description}</p> : null}
      </div>
      {actions ? <div className="page-heading-actions">{actions}</div> : null}
    </header>
  );
}

export function JsonBlock({ value }: { value: unknown }) {
  return <pre className="json-block">{JSON.stringify(value, null, 2)}</pre>;
}
