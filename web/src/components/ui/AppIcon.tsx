import type { CSSProperties, ComponentType } from 'react';
import {
  ApartmentOutlined,
  AppstoreOutlined,
  ArrowDownOutlined,
  ArrowRightOutlined,
  ArrowUpOutlined,
  AuditOutlined,
  CheckOutlined,
  ClearOutlined,
  CloseOutlined,
  CloudServerOutlined,
  CloudUploadOutlined,
  ClusterOutlined,
  CodeOutlined,
  CompressOutlined,
  CopyOutlined,
  DatabaseOutlined,
  DeleteOutlined,
  DesktopOutlined,
  DownloadOutlined,
  EditOutlined,
  EyeInvisibleOutlined,
  EyeOutlined,
  FileAddOutlined,
  FileExcelOutlined,
  FileImageOutlined,
  FileMarkdownOutlined,
  FileOutlined,
  FilePdfOutlined,
  FilePptOutlined,
  FileTextOutlined,
  FileWordOutlined,
  FileZipOutlined,
  FolderAddOutlined,
  FolderOpenOutlined,
  FolderOutlined,
  HddOutlined,
  HistoryOutlined,
  HolderOutlined,
  HomeOutlined,
  InboxOutlined,
  KeyOutlined,
  LeftOutlined,
  LinkOutlined,
  LockOutlined,
  LogoutOutlined,
  MailOutlined,
  MenuFoldOutlined,
  MenuOutlined,
  MenuUnfoldOutlined,
  MinusOutlined,
  MoonOutlined,
  MoreOutlined,
  PauseOutlined,
  PieChartOutlined,
  PlayCircleOutlined,
  PlusOutlined,
  QuestionCircleOutlined,
  ReloadOutlined,
  RetweetOutlined,
  RightOutlined,
  RollbackOutlined,
  SafetyCertificateOutlined,
  SaveOutlined,
  ScanOutlined,
  ScissorOutlined,
  SearchOutlined,
  SettingOutlined,
  ShareAltOutlined,
  SoundOutlined,
  StopOutlined,
  SunOutlined,
  SwapOutlined,
  TeamOutlined,
  ThunderboltOutlined,
  UpOutlined,
  UploadOutlined,
  UserOutlined,
  UserSwitchOutlined,
  VideoCameraOutlined,
  ZoomInOutlined,
  ZoomOutOutlined,
} from '@ant-design/icons';

export type IconSize = 'xs' | 'sm' | 'md' | 'lg' | 'xl' | '2xl';

const SIZE_MAP: Record<IconSize, number> = {
  xs: 12,
  sm: 14,
  md: 16,
  lg: 18,
  xl: 24,
  '2xl': 36,
};

/**
 * 统一图标注册表：全项目统一使用 @ant-design/icons 的 Outlined 线性风格图标，
 * 避免混用 Filled/TwoTone/Emoji 或自绘字符。
 */
export const ICONS = {
  // 导航与空间
  home: HomeOutlined,
  folder: FolderOutlined,
  folderOpen: FolderOpenOutlined,
  folderAdd: FolderAddOutlined,
  fileAdd: FileAddOutlined,
  team: TeamOutlined,
  cloudServer: CloudServerOutlined,
  database: DatabaseOutlined,
  storage: HddOutlined,
  mount: ApartmentOutlined,
  allSpaces: AppstoreOutlined,
  share: ShareAltOutlined,
  link: LinkOutlined,
  trash: DeleteOutlined,
  restore: RollbackOutlined,
  account: SafetyCertificateOutlined,
  user: UserOutlined,
  chown: UserSwitchOutlined,
  settings: SettingOutlined,

  // 文件与操作
  upload: UploadOutlined,
  cloudUpload: CloudUploadOutlined,
  download: DownloadOutlined,
  edit: EditOutlined,
  copy: CopyOutlined,
  move: ScissorOutlined,
  compress: CompressOutlined,
  extract: InboxOutlined,
  exchange: SwapOutlined,
  search: SearchOutlined,
  history: HistoryOutlined,
  refresh: ReloadOutlined,
  retry: RetweetOutlined,
  more: MoreOutlined,
  grip: HolderOutlined,
  plus: PlusOutlined,
  save: SaveOutlined,
  clear: ClearOutlined,
  check: CheckOutlined,
  close: CloseOutlined,
  minimize: MinusOutlined,
  expand: UpOutlined,
  pause: PauseOutlined,
  play: PlayCircleOutlined,
  stop: StopOutlined,

  // 视图与方向
  eye: EyeOutlined,
  eyeOff: EyeInvisibleOutlined,
  arrowUp: ArrowUpOutlined,
  arrowDown: ArrowDownOutlined,
  arrowRight: ArrowRightOutlined,
  left: LeftOutlined,
  right: RightOutlined,
  zoomIn: ZoomInOutlined,
  zoomOut: ZoomOutOutlined,
  menu: MenuOutlined,
  menuFold: MenuFoldOutlined,
  menuUnfold: MenuUnfoldOutlined,

  // 主题与系统
  sun: SunOutlined,
  moon: MoonOutlined,
  system: DesktopOutlined,
  help: QuestionCircleOutlined,
  logout: LogoutOutlined,
  lock: LockOutlined,
  key: KeyOutlined,
  mail: MailOutlined,
  audit: AuditOutlined,
  events: ThunderboltOutlined,
  cluster: ClusterOutlined,
  quota: PieChartOutlined,
  scan: ScanOutlined,

  // 文件类型
  file: FileOutlined,
  fileText: FileTextOutlined,
  fileCode: CodeOutlined,
  fileMarkdown: FileMarkdownOutlined,
  filePdf: FilePdfOutlined,
  fileWord: FileWordOutlined,
  fileExcel: FileExcelOutlined,
  filePpt: FilePptOutlined,
  fileImage: FileImageOutlined,
  fileAudio: SoundOutlined,
  fileVideo: VideoCameraOutlined,
  fileArchive: FileZipOutlined,
} satisfies Record<string, ComponentType<{ className?: string; style?: CSSProperties; spin?: boolean }>>;

export type IconName = keyof typeof ICONS;

export function AppIcon({
  name,
  size = 'md',
  spin = false,
  className,
  style,
}: {
  name: IconName;
  size?: IconSize | number;
  spin?: boolean;
  className?: string;
  style?: CSSProperties;
}) {
  const Component = ICONS[name];
  const fontSize = typeof size === 'number' ? size : SIZE_MAP[size];
  return (
    <Component
      spin={spin}
      className={className ? `fb-icon ${className}` : 'fb-icon'}
      style={{ fontSize, ...style }}
    />
  );
}
