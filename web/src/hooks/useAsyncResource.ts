import { useCallback, useEffect, useRef, useState } from 'react';
import { formatError } from './useFeedback';

export interface AsyncResourceOptions<T> {
  immediate?: boolean;
  initialData: T;
  deps?: ReadonlyArray<unknown>;
}

export interface AsyncResourceResult<T> {
  data: T;
  setData: React.Dispatch<React.SetStateAction<T>>;
  loading: boolean;
  error: string | null;
  reload: () => Promise<void>;
}

/**
 * 统一异步资源加载钩子：内建请求序号防竞态（stale response guard）与错误格式化。
 */
export function useAsyncResource<T>(
  fetcher: () => Promise<T>,
  options: AsyncResourceOptions<T>,
): AsyncResourceResult<T> {
  const { immediate = true, initialData, deps = [] } = options;
  const [data, setData] = useState<T>(initialData);
  const [loading, setLoading] = useState(immediate);
  const [error, setError] = useState<string | null>(null);
  const seqRef = useRef(0);
  const fetcherRef = useRef(fetcher);
  fetcherRef.current = fetcher;

  const reload = useCallback(async () => {
    const seq = ++seqRef.current;
    setLoading(true);
    try {
      const next = await fetcherRef.current();
      if (seq !== seqRef.current) return;
      setData(next);
      setError(null);
    } catch (reason) {
      if (seq !== seqRef.current) return;
      setError(formatError(reason));
    } finally {
      if (seq === seqRef.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    if (!immediate) return;
    void reload();
    return () => {
      seqRef.current += 1;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [immediate, reload, ...deps]);

  return { data, setData, loading, error, reload };
}
