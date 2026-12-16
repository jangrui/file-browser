import type { FileInfo } from '../types';
import { extension, fileKind } from '../utils';
import { AppIcon, type IconName } from './ui/AppIcon';

const WORD_EXTS = new Set(['doc', 'docx', 'odt', 'rtf']);
const SHEET_EXTS = new Set(['xls', 'xlsx', 'ods', 'csv', 'tsv']);
const SLIDE_EXTS = new Set(['ppt', 'pptx', 'odp']);
const DATA_EXTS = new Set(['json', 'jsonl', 'yaml', 'yml', 'toml', 'xml', 'sql']);
const MARKDOWN_EXTS = new Set(['md', 'markdown', 'rst']);

function resolveFileIcon(file: FileInfo): { name: IconName; tone: string } {
  const kind = fileKind(file);
  const ext = extension(file.name);

  if (kind === 'folder') return { name: 'folder', tone: 'folder' };
  if (kind === 'image') return { name: 'fileImage', tone: 'image' };
  if (kind === 'audio') return { name: 'fileAudio', tone: 'audio' };
  if (kind === 'video') return { name: 'fileVideo', tone: 'video' };
  if (kind === 'archive') return { name: 'fileArchive', tone: 'archive' };
  if (ext === 'pdf') return { name: 'filePdf', tone: 'pdf' };
  if (WORD_EXTS.has(ext)) return { name: 'fileWord', tone: 'doc' };
  if (SHEET_EXTS.has(ext)) return { name: 'fileExcel', tone: 'sheet' };
  if (SLIDE_EXTS.has(ext)) return { name: 'filePpt', tone: 'slide' };
  if (MARKDOWN_EXTS.has(ext)) return { name: 'fileMarkdown', tone: 'text' };
  if (DATA_EXTS.has(ext)) return { name: 'database', tone: 'data' };
  if (kind === 'text') return { name: 'fileCode', tone: 'text' };
  return { name: 'file', tone: 'plain' };
}

export default function FileIcon({ file, size = 18 }: { file: FileInfo; size?: number }) {
  const { name, tone } = resolveFileIcon(file);
  return <AppIcon name={name} size={size} className={`file-icon ${tone}`} />;
}
