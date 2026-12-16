import { useState } from 'react';
import type { Branding } from '../../types';

export function BrandMark({
  branding,
  variant = 'sidebar',
}: {
  branding?: Branding;
  variant?: 'sidebar' | 'login' | 'public';
}) {
  const [imgFailed, setImgFailed] = useState(false);
  const cls = variant === 'login' ? 'login-mark' : variant === 'public' ? 'public-brand-mark' : 'brand-mark';
  const label = (branding?.name || 'FB').slice(0, 2).toUpperCase();

  if (branding?.logo_url && !imgFailed) {
    return (
      <span className={cls}>
        <img src={branding.logo_url} alt={branding.name || '平台标识'} onError={() => setImgFailed(true)} />
      </span>
    );
  }

  return <span className={cls}>{label === '文件' ? 'FB' : label}</span>;
}
