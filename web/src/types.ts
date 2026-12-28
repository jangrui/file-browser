export type JsonValue = string | number | boolean | null | JsonValue[] | { [key: string]: JsonValue };
export type JsonRecord = Record<string, unknown>;

export interface ListResult<T> {
  items: T[];
  total: number;
}

export interface ApiErrorShape {
  code: string;
  message: string;
  details?: unknown;
}

export interface User {
  id: number;
  username: string;
  display_name?: string;
  email?: string;
  role: 'admin' | 'user' | string;
  status?: string;
  uid?: number;
  gid?: number;
  primary_group_id?: number | null;
  quota_bytes?: number;
  quota_files?: number;
  source?: string;
  permissions?: string;
  description?: string;
  created_at?: string;
  updated_at?: string;
  password?: never;
}

export interface Membership {
  group_id: number;
  name: string;
  display_name?: string;
  gid?: number;
  read_only?: boolean;
  is_admin?: boolean;
}

export interface MeResult {
  user: User;
  groups?: Membership[];
  permissions?: string[];
  provider?: string;
  expires_at?: string;
}

export interface AuthProvider {
  id: string;
  name: string;
  type: string;
  login_url?: string;
  icon?: string;
}

export interface Branding {
  name?: string;
  logo_url?: string;
  favicon_url?: string;
  primary_color?: string;
  footer?: string;
  login_notice?: string;
  subtitle?: string;
  login_title?: string;
  login_description?: string;
  default_theme?: string;
}

export interface SystemInfo {
  version?: string;
  branding?: Branding;
  features?: Record<string, unknown>;
  upload?: {
    max_file_size?: number;
    max_text_size?: number;
    chunk_size?: number;
    max_zip_files?: number;
    max_tree_items?: number;
  };
  auth?: {
    providers?: AuthProvider[];
    password_min_length?: number;
    session_ttl_seconds?: number;
  };
}

export interface FileInfo {
  name: string;
  path: string;
  size: number;
  is_dir: boolean;
  mod_time: string;
  ctime?: string;
  mode?: number;
  uid?: number;
  gid?: number;
  owner?: string;
  mime?: string;
  is_symlink?: boolean;
  read_only?: boolean;
  virtual?: boolean;
  extra?: Record<string, unknown>;
}

export interface MountView {
  key: string;
  path: string;
  kind: string;
  name: string;
  mount_id?: number;
  storage_id?: number;
  storage_name?: string;
  read_only?: boolean;
  delete_mode?: 'trash' | 'permanent' | 'unavailable';
  sort_order?: number;
  source?: string;
  extra?: Record<string, unknown>;
}

export interface ContentResult {
  path: string;
  content: string;
  etag: string;
  size: number;
  mime?: string;
}

export interface ContentSaveResult {
  path: string;
  etag: string;
  size: number;
}

export interface TaskRecord {
  id?: string | number;
  type?: string;
  status?: string;
  progress?: number;
  total?: number;
  processed?: number;
  error?: string;
  created_at?: string;
  updated_at?: string;
  [key: string]: unknown;
}

export interface TransferRecord {
  id: string;
  label: string;
  kind: 'upload' | 'task';
  status: 'pending' | 'running' | 'paused' | 'success' | 'error' | 'cancelled';
  progress: number;
  size: number;
  uploaded?: number;
  message?: string;
  stage?: 'uploading' | 'publishing';
  sha256?: string;
  endpoint?: string;
  taskId?: string;
  targetDirectory?: string;
  targetPath?: string;
  originalFile?: { name: string; type: string; lastModified: number };
}

export interface ShareRecord {
  id?: string | number;
  token?: string;
  path?: string;
  name?: string;
  permissions?: string;
  expires_at?: string | null;
  created_at?: string;
  [key: string]: unknown;
}

export interface ShareInfo {
  name?: string;
  requires_password?: boolean;
  requires_email?: boolean;
  read_only?: boolean;
  can_upload?: boolean;
  expires_at?: string;
  [key: string]: unknown;
}

export interface SettingEntry {
  key: string;
  value: unknown;
  secret?: boolean;
  updated_at?: string;
}

export interface Group {
  id: number;
  name: string;
  display_name?: string;
  gid?: number;
  quota_bytes?: number;
  quota_files?: number;
  source?: string;
  description?: string;
  member_ids?: number[];
  created_at?: string;
  updated_at?: string;
  [key: string]: unknown;
}

export interface Storage {
  id: number;
  name: string;
  type: string;
  config?: Record<string, unknown>;
  is_primary?: boolean;
  enabled?: boolean;
  owner_id?: number | null;
  created_at?: string;
  updated_at?: string;
}

export interface Grant {
  type: string;
  id: number;
  read_only?: boolean;
}

export interface Mount {
  id: number;
  key: string;
  kind: string;
  name?: string;
  storage_id: number;
  path_template: string;
  read_only?: boolean;
  require_grant?: boolean;
  grants?: Grant[];
  auto_create?: boolean;
  enabled?: boolean;
  sort_order?: number;
  description?: string;
  created_at?: string;
  updated_at?: string;
}

export interface SearchResult {
  path: string;
  name?: string;
  size?: number;
  is_dir?: boolean;
  mod_time?: string;
  [key: string]: unknown;
}

export interface HistoryEntry {
  path: string;
  mount?: string;
  created_at?: string;
  [key: string]: unknown;
}
