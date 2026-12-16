import { useEffect, useMemo, useRef, useState } from 'react';
import { Alert, Button, Divider, Input, Modal, Space, Spin, Tag, Typography } from 'antd';
import CodeMirror, { type ReactCodeMirrorRef } from '@uiw/react-codemirror';
import { ApiError, absoluteUrl, api, downloadUrl } from '../api/client';
import { formatError, useFeedback } from '../hooks/useFeedback';
import { useResolvedTheme } from '../theme/ThemeProvider';
import type { FileInfo } from '../types';
import {
  extension,
  formatBytes,
  formatDate,
  isAudio,
  isBrowserSafeImage,
  isText,
  isVideo,
  normalizePath,
  parentPath,
} from '../utils';
import FileIcon from './FileIcon';
import { AppIcon } from './ui/AppIcon';

interface LabelBox {
  x: number;
  y: number;
  width: number;
  height: number;
  label: string;
}

function asRecord(value: unknown): Record<string, unknown> | null {
  return value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : null;
}

function percent(value: unknown): number | null {
  const number = Number(value);
  if (!Number.isFinite(number)) return null;
  return number <= 1 && number >= 0 ? number * 100 : number;
}

function extractBoxes(payload: unknown): LabelBox[] {
  const results: unknown[] = [];
  function gather(value: unknown): void {
    if (Array.isArray(value)) {
      for (const item of value) gather(item);
      return;
    }
    const record = asRecord(value);
    if (!record) return;
    if (Array.isArray(record.result)) results.push(...record.result);
    for (const key of ['annotations', 'predictions', 'results']) {
      if (Array.isArray(record[key])) gather(record[key]);
    }
  }
  gather(payload);
  return results.flatMap((item) => {
    const record = asRecord(item);
    const value = asRecord(record?.value);
    if (!value) return [];
    const x = percent(value.x);
    const y = percent(value.y);
    const width = percent(value.width);
    const height = percent(value.height);
    if (x === null || y === null || width === null || height === null) return [];
    const labels = value.rectanglelabels;
    const label = Array.isArray(labels) ? labels.map(String).join(', ') : String(labels || '');
    return [{ x, y, width, height, label }];
  });
}

function isOfficeDocument(file: FileInfo): boolean {
  return ['doc', 'docx', 'xls', 'xlsx', 'ppt', 'pptx', 'odt', 'ods', 'odp'].includes(extension(file.name));
}

export default function PreviewModal({
  file,
  siblings,
  features,
  onClose,
  onChangeFile,
}: {
  file: FileInfo | null;
  siblings: FileInfo[];
  features?: Record<string, unknown>;
  onClose: () => void;
  onChangeFile: (file: FileInfo) => void;
}) {
  const feedback = useFeedback();
  const resolvedTheme = useResolvedTheme();
  const editorRef = useRef<ReactCodeMirrorRef>(null);
  const [content, setContent] = useState('');
  const [etag, setEtag] = useState('');
  const [dirty, setDirty] = useState(false);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [mediaError, setMediaError] = useState(false);
  const [audioPlaying, setAudioPlaying] = useState(false);
  const [zoom, setZoom] = useState(1);
  const [searchText, setSearchText] = useState('');
  const [replaceText, setReplaceText] = useState('');
  const [searchPosition, setSearchPosition] = useState(0);
  const [labels, setLabels] = useState<LabelBox[]>([]);
  const [labelError, setLabelError] = useState<string | null>(null);
  const [annotationVisible, setAnnotationVisible] = useState(true);

  const imageFiles = useMemo(() => siblings.filter(isBrowserSafeImage), [siblings]);
  const imageIndex = file ? imageFiles.findIndex((item) => normalizePath(item.path) === normalizePath(file.path)) : -1;

  useEffect(() => {
    setMediaError(false);
    setAudioPlaying(false);
    setZoom(1);
    setLabels([]);
    setLabelError(null);
    setDirty(false);
    setLoadError(null);
    if (!file || !isText(file)) return;
    let cancelled = false;
    setLoading(true);
    api.readContent(normalizePath(file.path))
      .then((result) => {
        if (cancelled) return;
        if (typeof result?.content !== 'string' || !result.etag) {
          throw new Error('文本内容读取不完整，请重新载入');
        }
        setContent(result.content);
        setEtag(result.etag);
      })
      .catch((error) => {
        if (!cancelled) setLoadError(formatError(error));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [file]);

  useEffect(() => {
    if (!file || !isBrowserSafeImage(file)) return;
    let cancelled = false;
    const name = `${file.name.replace(/\.[^.]+$/, '')}.json`;
    const labelPath = normalizePath(`${parentPath(file.path)}/${name}`);
    api.readContent(labelPath)
      .then((result) => {
        if (cancelled) return;
        const parsed = JSON.parse(result.content) as unknown;
        setLabels(extractBoxes(parsed));
      })
      .catch(() => {
        if (!cancelled) setLabels([]);
      });
    return () => {
      cancelled = true;
    };
  }, [file]);

  useEffect(() => {
    function onKeyDown(event: KeyboardEvent) {
      if (!file || !isBrowserSafeImage(file) || event.defaultPrevented) return;
      const target = event.target as HTMLElement | null;
      if (target?.matches('input, textarea, [contenteditable="true"]')) return;
      if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return;
      const offset = event.key === 'ArrowLeft' ? -1 : 1;
      const nextIndex = imageIndex + offset;
      if (nextIndex >= 0 && nextIndex < imageFiles.length) onChangeFile(imageFiles[nextIndex]);
    }
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [file, imageFiles, imageIndex, onChangeFile]);

  if (!file) return null;

  async function saveText() {
    if (!file) return;
    if (!etag) {
      feedback.error(new Error('文件版本信息不完整，请重新载入后保存'), '保存失败');
      return;
    }
    setSaving(true);
    try {
      const result = await api.saveContent(normalizePath(file.path), content, etag);
      if (!result?.etag) throw new Error('保存状态无法确认，请重新载入后检查文件');
      setEtag(result.etag);
      setDirty(false);
      feedback.success('文本已保存');
    } catch (error) {
      if (error instanceof ApiError && error.status === 412) {
        setLoadError('文件已被其他会话修改，请重新载入后再编辑。');
      } else {
        setLoadError(formatError(error));
      }
    } finally {
      setSaving(false);
    }
  }

  async function reloadText() {
    if (!file) return;
    setLoading(true);
    setLoadError(null);
    try {
      const result = await api.readContent(normalizePath(file.path));
      if (typeof result.content !== 'string' || !result.etag) throw new Error('文本内容读取不完整，请稍后重试');
      setContent(result.content);
      setEtag(result.etag);
      setDirty(false);
    } catch (error) {
      setLoadError(formatError(error));
    } finally {
      setLoading(false);
    }
  }

  function findNext() {
    if (!searchText) return;
    const start = searchPosition > content.length ? 0 : searchPosition;
    let index = content.toLowerCase().indexOf(searchText.toLowerCase(), start);
    if (index < 0) index = content.toLowerCase().indexOf(searchText.toLowerCase(), 0);
    if (index < 0) {
      feedback.info('没有找到匹配文本');
      setSearchPosition(0);
      return;
    }
    editorRef.current?.view?.dispatch({
      selection: { anchor: index, head: index + searchText.length },
      scrollIntoView: true,
    });
    setSearchPosition(index + searchText.length);
  }

  function replaceAll() {
    if (!searchText) return;
    const parts = content.split(searchText);
    const count = parts.length - 1;
    if (!count) {
      feedback.info('没有找到可替换文本');
      return;
    }
    setContent(parts.join(replaceText));
    setDirty(true);
    feedback.success(`已替换 ${count} 处`);
  }

  async function openWithWopi() {
    if (!file) return;
    try {
      const result = await api.wopiOpen(normalizePath(file.path));
      const url = String(result.editor_url || result.url || '');
      const token = String(result.access_token || '');
      if (!url) throw new Error('在线编辑入口暂不可用，请稍后重试');
      const target = token ? `${url}${url.includes('?') ? '&' : '?'}access_token=${encodeURIComponent(token)}` : url;
      window.open(target, '_blank', 'noopener,noreferrer');
    } catch (error) {
      feedback.error(error, '在线编辑入口不可用');
    }
  }

  const imageUrl = absoluteUrl('/fs/download', { path: file.path, inline: 1 });
  const audio = isAudio(file);
  const video = isVideo(file);
  const image = isBrowserSafeImage(file);
  const text = isText(file);
  const ext = (extension(file.name) || 'FILE').toUpperCase();

  return (
    <Modal
      open
      className="preview-modal"
      width={1080}
      footer={null}
      onCancel={onClose}
      title={(
        <div className="preview-title">
          <div>
            <strong>{file.name}</strong>
            <span>{formatBytes(file.size)} · {formatDate(file.mod_time)}</span>
          </div>
          <Space>
            {image ? (
              <>
                <Button
                  size="small"
                  icon={<AppIcon name="left" size="xs" />}
                  disabled={imageIndex <= 0}
                  aria-label="上一张图片"
                  onClick={() => onChangeFile(imageFiles[imageIndex - 1])}
                />
                <Button
                  size="small"
                  icon={<AppIcon name="right" size="xs" />}
                  disabled={imageIndex < 0 || imageIndex >= imageFiles.length - 1}
                  aria-label="下一张图片"
                  onClick={() => onChangeFile(imageFiles[imageIndex + 1])}
                />
              </>
            ) : null}
            <Button
              size="small"
              icon={<AppIcon name="download" size="sm" />}
              href={downloadUrl([normalizePath(file.path)])}
            >
              下载
            </Button>
          </Space>
        </div>
      )}
    >
      {text ? (
        <div className="text-preview">
          {loadError ? <Alert type="error" showIcon message="文本加载失败" description={loadError} /> : null}
          <div className="editor-tools">
            <Input
              allowClear
              prefix={<AppIcon name="search" size="sm" />}
              value={searchText}
              placeholder="查找"
              onChange={(event) => {
                setSearchText(event.target.value);
                setSearchPosition(0);
              }}
              onPressEnter={findNext}
            />
            <Input
              allowClear
              value={replaceText}
              placeholder="替换为"
              onChange={(event) => setReplaceText(event.target.value)}
            />
            <Button onClick={findNext}>查找下一个</Button>
            <Button onClick={replaceAll}>全部替换</Button>
            <div className="editor-spacer" />
            {dirty ? <Tag color="warning">未保存</Tag> : <Tag color="success">已同步</Tag>}
            <Button icon={<AppIcon name="refresh" size="sm" />} onClick={() => void reloadText()} loading={loading}>
              重新载入
            </Button>
            <Button
              type="primary"
              icon={<AppIcon name="save" size="sm" />}
              onClick={() => void saveText()}
              loading={saving}
              disabled={!dirty || Boolean(loadError)}
            >
              保存
            </Button>
          </div>
          {loading ? (
            <div className="preview-loading"><Spin /><span>读取文本</span></div>
          ) : (
            <CodeMirror
              ref={editorRef}
              value={content}
              theme={resolvedTheme}
              height="min(62vh, 680px)"
              onChange={(value) => {
                setContent(value);
                setDirty(true);
              }}
              basicSetup={{
                lineNumbers: true,
                foldGutter: false,
                highlightActiveLine: true,
                highlightSelectionMatches: true,
                searchKeymap: true,
              }}
              className="code-editor"
            />
          )}
          <div className="preview-meta">
            <span>{dirty ? '有未保存的修改' : '内容已同步'}</span>
            <span>{content.length.toLocaleString('zh-CN')} 字符</span>
          </div>
        </div>
      ) : image ? (
        <div className="image-preview">
          <div className="image-toolbar">
            <Button
              icon={<AppIcon name="zoomOut" size="sm" />}
              aria-label="缩小图片"
              onClick={() => setZoom((value) => Math.max(0.25, value - 0.25))}
            />
            <span>{Math.round(zoom * 100)}%</span>
            <Button
              icon={<AppIcon name="zoomIn" size="sm" />}
              aria-label="放大图片"
              onClick={() => setZoom((value) => Math.min(4, value + 0.25))}
            />
            <Button type="text" onClick={() => setZoom(1)}>适应</Button>
            {labels.length ? (
              <Button type="text" onClick={() => setAnnotationVisible(!annotationVisible)}>
                {annotationVisible ? '隐藏标注' : `显示标注 (${labels.length})`}
              </Button>
            ) : null}
          </div>
          {mediaError ? (
            <Alert
              type="error"
              showIcon
              message="图片加载失败"
              description="下载预览接口未返回可展示的图片，可能已失效、被权限拒绝或不是受支持的格式。"
            />
          ) : (
            <div className="image-scroll">
              <div className="image-stage" style={{ width: `${zoom * 100}%` }}>
                <img
                  src={imageUrl}
                  alt={file.name}
                  onError={() => setMediaError(true)}
                />
                {annotationVisible ? labels.map((box, index) => (
                  <div
                    className="annotation-box"
                    key={`${box.label}-${index}`}
                    style={{
                      left: `${box.x}%`,
                      top: `${box.y}%`,
                      width: `${box.width}%`,
                      height: `${box.height}%`,
                    }}
                    title={box.label}
                  >
                    {box.label ? <span>{box.label}</span> : null}
                  </div>
                )) : null}
              </div>
            </div>
          )}
          {labelError ? <Alert type="warning" showIcon message={labelError} /> : null}
        </div>
      ) : audio || video ? (
        <div className="media-preview">
          {mediaError ? <Alert type="error" showIcon message="媒体加载失败" description="请使用下载按钮检查格式或权限。" /> : null}
          {video ? (
            <video
              controls
              preload="metadata"
              src={imageUrl}
              onError={() => setMediaError(true)}
            />
          ) : (
            <div className="audio-card">
              <div className={`audio-visual${audioPlaying ? ' is-playing' : ''}`} aria-hidden="true">
                <span /><span /><span /><span /><span />
              </div>
              <audio
                controls
                preload="metadata"
                src={imageUrl}
                onPlay={() => setAudioPlaying(true)}
                onPause={() => setAudioPlaying(false)}
                onEnded={() => setAudioPlaying(false)}
                onError={() => setMediaError(true)}
              />
            </div>
          )}
          <Typography.Paragraph type="secondary">
            媒体内容通过权限校验后由浏览器按需读取。
          </Typography.Paragraph>
        </div>
      ) : (
        <div className="generic-preview">
          <div className="generic-icon">
            <FileIcon file={file} size={36} />
            <span className="generic-file-ext">{ext}</span>
          </div>
          <Typography.Title level={3}>该格式暂不支持内嵌预览</Typography.Title>
          <Typography.Paragraph type="secondary">
            {file.mime || 'MIME 未返回'}。为避免 HTML、SVG 或未知二进制内容执行，工作台仅提供安全下载。
          </Typography.Paragraph>
          {isOfficeDocument(file) ? (
            <>
              <Divider />
              <Typography.Paragraph type="secondary">
                WOPI 在线协作入口由后端功能开关和 Collabora / OnlyOffice 配置决定。
              </Typography.Paragraph>
              <Button onClick={() => void openWithWopi()} disabled={features?.wopi === false}>尝试在线编辑</Button>
            </>
          ) : null}
          <Button
            type="primary"
            icon={<AppIcon name="download" size="sm" />}
            href={downloadUrl([normalizePath(file.path)])}
          >
            安全下载
          </Button>
        </div>
      )}
    </Modal>
  );
}
