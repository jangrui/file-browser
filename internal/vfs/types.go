// Package vfs 定义存储后端接口、本地后端（基于 os.Root）、挂载解析与 UserFS。
//
// 所有协议（HTTP / TUS / SFTP / WebDAV / WOPI / 后台任务 / 分享）访问用户数据都必须经过
// Manager.For 返回的 UserFS，它统一负责：路径清洗与越权防护、权限位与只读挂载、配额检查、
// 属主（chown + umask）、事件发布、删除拦截（回收站）。
package vfs

import (
	"context"
	"io"
	"io/fs"
	"strings"
	"time"

	"filebrowser/internal/store"
)

// FileInfo 文件信息。Path 在 Backend 层为后端内相对路径，在 UserFS 层为用户可见的虚拟路径。
type FileInfo struct {
	PublicationID string         `json:"-"` // 仅用于服务端核验上传发布。
	Name          string         `json:"name"`
	Path          string         `json:"path"`
	Size          int64          `json:"size"`
	IsDir         bool           `json:"is_dir"`
	ModTime       time.Time      `json:"mod_time"`
	CTime         time.Time      `json:"ctime,omitzero"`
	Mode          fs.FileMode    `json:"mode"`
	UID           int            `json:"uid"`
	GID           int            `json:"gid"`
	Owner         string         `json:"owner,omitempty"`
	MIME          string         `json:"mime,omitempty"`
	IsSymlink     bool           `json:"is_symlink,omitempty"`
	ReadOnly      bool           `json:"read_only,omitempty"` // UserFS 填充：当前主体对该位置只读
	Virtual       bool           `json:"virtual,omitempty"`   // UserFS 填充：根目录或挂载的虚拟上级目录
	Extra         map[string]any `json:"extra,omitempty"`     // 模块可附加信息（如共享标记）
}

// Caps 后端能力。
type Caps struct {
	RandomWrite bool // 支持 OpenWriter 指定 offset / WriteAt
	Chown       bool // 支持 chown
	Chmod       bool // 支持 chmod（显式实现 Chmodder）
	RealPath    bool // 对应真实本地路径（实现 RealPather）
	Symlink     bool // 存在符号链接语义
	Rename      bool // 原子重命名（对象存储通常为复制+删除）
}

// Backend 存储后端。name 为后端内相对路径（"/" 分隔，"" 或 "." 表示后端根），实现必须拒绝越出后端根的访问。
type Backend interface {
	Stat(ctx context.Context, name string) (FileInfo, error)
	ReadDir(ctx context.Context, name string) ([]FileInfo, error)
	Open(ctx context.Context, name string) (io.ReadSeekCloser, error)
	// OpenWriter 以 os.O_* 标志打开写入；offset>0 时从该偏移写（需 RandomWrite 能力或 offset 等于当前大小）。
	OpenWriter(ctx context.Context, name string, flag int, offset int64) (io.WriteCloser, error)
	Mkdir(ctx context.Context, name string) error
	MkdirAll(ctx context.Context, name string) error
	Remove(ctx context.Context, name string) error
	RemoveAll(ctx context.Context, name string) error
	Rename(ctx context.Context, oldname, newname string) error
	Chown(ctx context.Context, name string, uid, gid int) error
	Chtimes(ctx context.Context, name string, atime, mtime time.Time) error
	Capabilities() Caps
	Close() error
}

// RealPather 可选接口：返回后端路径对应的本地真实路径（仅用于调用外部工具，访问仍应经 Backend）。
type RealPather interface {
	RealPath(name string) (string, error)
}

// Chmodder 可选接口：后端支持修改 POSIX 权限。Backend 必需接口保持不变，避免影响对象存储代理。
type Chmodder interface {
	Chmod(ctx context.Context, name string, mode fs.FileMode) error
}

// NoReplacePublisher 是可选的无覆盖发布接口。它把隐藏暂存对象 oldname 发布为
// newname；newname 已存在时必须返回 already_exists/409，不能覆盖。实现不得在
// 不支持原子语义时退化为“先检查再覆盖”。
type NoReplacePublisher interface {
	PublishNoReplace(ctx context.Context, oldname, newname string) error
}

// BackendOptions 后端创建参数（由 Manager 根据配置计算）。
type BackendOptions struct {
	FileMode fs.FileMode // 新建文件权限（已应用 umask），默认 0640
	DirMode  fs.FileMode // 新建目录权限（已应用 umask），默认 0750
}

// BackendFactory 根据 Storage 记录创建后端。s3fs 等模块通过 Manager.RegisterBackendFactory 注册。
type BackendFactory func(ctx context.Context, st store.Storage, opts BackendOptions) (Backend, error)

// Perm 用户级权限位。
type Perm uint32

// 权限位。
const (
	PermList Perm = 1 << iota
	PermDownload
	PermUpload
	PermOverwrite
	PermDelete
	PermRename
	PermMkdir
	PermShare
	PermChown

	PermAll  = PermList | PermDownload | PermUpload | PermOverwrite | PermDelete | PermRename | PermMkdir | PermShare | PermChown
	PermRead = PermList | PermDownload
)

var permNames = []struct {
	p Perm
	n string
}{
	{PermList, "list"}, {PermDownload, "download"}, {PermUpload, "upload"}, {PermOverwrite, "overwrite"},
	{PermDelete, "delete"}, {PermRename, "rename"}, {PermMkdir, "mkdir"}, {PermShare, "share"}, {PermChown, "chown"},
}

// PermNames 返回全部权限位名称。
func PermNames() []string {
	out := make([]string, len(permNames))
	for i, x := range permNames {
		out[i] = x.n
	}
	return out
}

// ParsePerms 解析逗号分隔权限串；"*" 或空串表示全部。未知项忽略。
func ParsePerms(s string) Perm {
	s = strings.TrimSpace(s)
	if s == "" || s == "*" {
		return PermAll
	}
	var p Perm
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "*" {
			return PermAll
		}
		for _, x := range permNames {
			if x.n == part {
				p |= x.p
			}
		}
	}
	return p
}

// Has 是否拥有全部给定权限。
func (p Perm) Has(q Perm) bool { return p&q == q }

// String 返回逗号分隔权限串（全部时为 "*"）。
func (p Perm) String() string {
	if p == PermAll {
		return "*"
	}
	var parts []string
	for _, x := range permNames {
		if p&x.p != 0 {
			parts = append(parts, x.n)
		}
	}
	return strings.Join(parts, ",")
}

// List 返回权限名列表。
func (p Perm) List() []string {
	var parts []string
	for _, x := range permNames {
		if p&x.p != 0 {
			parts = append(parts, x.n)
		}
	}
	return parts
}

// Principal 访问主体：已认证用户，或受限主体（分享链接访问时 Scope 限定到某子树）。
type Principal struct {
	UserID     uint
	Username   string
	Role       string
	UID        int
	GID        int
	Groups     []store.Membership
	Perms      Perm
	QuotaBytes int64
	QuotaFiles int64
	// FirstUploadAt / FirstDownloadAt 用于判断是否需要发布 first-* 事件。
	FirstUploadAt   *time.Time
	FirstDownloadAt *time.Time
	// Scope 非 nil 时为受限主体：所有路径相对于 Scope.Root 解析，权限与 Scope.Perms 取交集。
	Scope *Scope
}

// Scope 受限访问范围（分享链接等）。
type Scope struct {
	Root     string         // 真实虚拟路径，如 /home/alice/proj；受限主体看到的 "/" 即此目录
	Perms    Perm           // 允许的权限（与用户权限取交集）
	ShareID  string         // 来源标识（审计用）
	ReadOnly bool           // 强制只读
	Extra    map[string]any // 模块自定义
}

// NewPrincipal 由用户与组成员关系构造主体。
func NewPrincipal(u *store.User, groups []store.Membership) *Principal {
	return &Principal{
		UserID: u.ID, Username: u.Username, Role: u.Role, UID: u.UID, GID: u.GID,
		Groups: groups, Perms: ParsePerms(u.Permissions),
		QuotaBytes: u.QuotaBytes, QuotaFiles: u.QuotaFiles,
		FirstUploadAt: u.FirstUploadAt, FirstDownloadAt: u.FirstDownloadAt,
	}
}

// IsAdmin 是否管理员（受限主体永远不是管理员）。
func (p *Principal) IsAdmin() bool { return p != nil && p.Role == store.RoleAdmin && p.Scope == nil }

// EffectivePerms 返回生效权限（考虑 Scope）。
func (p *Principal) EffectivePerms() Perm {
	if p.Scope != nil {
		perm := p.Perms & p.Scope.Perms
		if p.Scope.ReadOnly {
			perm &= PermRead
		}
		return perm
	}
	return p.Perms
}

// InGroup 是否属于组。
func (p *Principal) InGroup(id uint) (store.Membership, bool) {
	for _, g := range p.Groups {
		if g.GroupID == id {
			return g, true
		}
	}
	return store.Membership{}, false
}

// 协议标识。
const (
	ProtoHTTP   = "http"
	ProtoTUS    = "tus"
	ProtoSFTP   = "sftp"
	ProtoWebDAV = "webdav"
	ProtoWOPI   = "wopi"
	ProtoTask   = "task"
	ProtoShare  = "share"
	ProtoSystem = "system"
)

// ReqMeta 请求元信息（审计/事件使用）。
type ReqMeta struct {
	Protocol  string
	IP        string
	UserAgent string
	SessionID string
}

// MountView 解析后的挂载（对某个主体）。
type MountView struct {
	Key         string         `json:"key"`  // 虚拟路径首段（可含 "/"，如 groups/atmos）
	Path        string         `json:"path"` // "/" + Key
	Kind        string         `json:"kind"`
	Name        string         `json:"name"`
	MountID     uint           `json:"mount_id,omitempty"`
	StorageID   uint           `json:"storage_id"`
	StorageName string         `json:"storage_name,omitempty"`
	Root        string         `json:"-"` // 后端内基础路径
	ReadOnly    bool           `json:"read_only"`
	DeleteMode  string         `json:"delete_mode"`
	OwnerUID    int            `json:"-"` // 新建文件属主覆盖（0 用主体 UID）
	OwnerGID    int            `json:"-"` // 新建文件属组覆盖（如组空间用组 GID）
	NewDirMode  fs.FileMode    `json:"-"` // 新建目录目标权限（0 表示使用后端默认）
	NewFileMode fs.FileMode    `json:"-"` // 新建文件目标权限（0 表示使用后端默认）
	SortOrder   int            `json:"sort_order"`
	Source      string         `json:"source,omitempty"` // 由 MountResolver 注入时为其名称
	Extra       map[string]any `json:"extra,omitempty"`
	Backend     Backend        `json:"-"` // 已绑定到 Mount.Path 的后端边界；普通文件操作必须使用此字段
	// StorageBackend 是未收窄的存储后端，仅供回收站/配额等受信模块跨挂载操作。
	// 不得用于响应主体可控路径；StorageBackend 与完整 BackendPath 搭配使用。
	StorageBackend Backend `json:"-"`

	backendBase  string  // Mount.Path 对应的完整后端基准；Scope 时比 Root 更深
	boundBackend Backend // UserFS 使用的挂载/Scope 级边界
}

// MountResolver 额外挂载解析钩子：share 模块据此把「共享给我的」注入为虚拟挂载。
// 返回的 MountView 必须设置 Key、Kind、Backend、Root；可通过 Manager.Backend 获取存储后端。
type MountResolver func(ctx context.Context, p *Principal) ([]MountView, error)

// QuotaRequest 配额检查请求。
type QuotaRequest struct {
	Principal   *Principal
	Meta        ReqMeta
	Mount       *MountView
	VirtualPath string
	BackendPath string
	Size        int64 // 预计写入字节数，-1 未知
	OldSize     int64 // 覆盖写时原文件大小
	NewFile     bool  // 是否新建文件（文件数配额）
}

// QuotaChecker 配额检查（quota 模块实现；基础层默认不限制）。
type QuotaChecker interface {
	// CheckWrite 写入前检查，返回允许写入的最大字节数（-1 不限）；超额时返回 errs.QuotaExceeded。
	CheckWrite(ctx context.Context, req QuotaRequest) (limit int64, err error)
}

// UploadCandidate 上传发布前的只读候选。Open 每次返回一个新的 seekable reader，
// 并在 VFS 的临时 sibling 上读取；validators 完成前目标路径不会出现。
type UploadCandidate struct {
	Principal   *Principal
	Meta        ReqMeta
	VirtualPath string
	Size        int64
	Open        func(context.Context) (io.ReadSeekCloser, error)
	Overwrite   bool
	MountKey    string
}

// UploadValidator 在上传关闭后、原子发布前检查候选内容。
type UploadValidator interface {
	ValidateUpload(ctx context.Context, candidate UploadCandidate) error
}

// UploadValidatorFunc 便于直接注册函数。
type UploadValidatorFunc func(ctx context.Context, candidate UploadCandidate) error

// ValidateUpload 实现 UploadValidator。
func (f UploadValidatorFunc) ValidateUpload(ctx context.Context, candidate UploadCandidate) error {
	return f(ctx, candidate)
}

// NoQuota 空实现。
type NoQuota struct{}

// CheckWrite 不做限制。
func (NoQuota) CheckWrite(context.Context, QuotaRequest) (int64, error) { return -1, nil }

// DeleteRequest 删除拦截请求。
type DeleteRequest struct {
	FS          UserFS
	Principal   *Principal
	Meta        ReqMeta
	Mount       *MountView
	Backend     Backend
	BackendPath string
	VirtualPath string
	Info        FileInfo
	Recursive   bool
}

// DeleteInterceptor 删除拦截器（trash 模块把删除改为移入回收站）。
type DeleteInterceptor interface {
	// InterceptDelete 返回 handled=true 表示已处理（如已移入回收站），UserFS 不再真正删除。
	InterceptDelete(ctx context.Context, req DeleteRequest) (handled bool, err error)
}

// TrashRestoreRequest 是回收站受信恢复请求。Source 是完整 storage 相对路径，
// 且必须位于 .fb-trash；VirtualPath 是恢复目标在 UserFS 中的虚拟路径。
// MountKey/MountRoot 必须与 Resolve 后的目标挂载一致，StorageID 必须一致。
type TrashRestoreRequest struct {
	// Principal 是发起恢复的操作者。非本人恢复时 VFS 仅允许管理员，或条目目标位于
	// Principal 可管理的组挂载中；不能借此取得原属主范围外的访问权。
	Principal *Principal
	// Owner 是回收站条目原属主，也是目标虚拟路径重新解析和权限检查使用的主体。
	// nil 表示条目属于 Principal 本人。
	Owner       *Principal
	Meta        ReqMeta
	StorageID   uint
	MountKey    string
	MountRoot   string
	Source      string
	VirtualPath string
}

type permanentKey struct{}
type requireTrashKey struct{}

// WithRequiredTrash 禁止在无法移入回收站时退回到永久删除。
func WithRequiredTrash(ctx context.Context) context.Context {
	return context.WithValue(ctx, requireTrashKey{}, true)
}

// WithPermanentDelete 返回标记为「永久删除」的 context：UserFS 删除时跳过 DeleteInterceptor（回收站清空等使用）。
func WithPermanentDelete(ctx context.Context) context.Context {
	return context.WithValue(ctx, permanentKey{}, true)
}

// IsPermanentDelete 判断 context 是否标记为永久删除。
func IsPermanentDelete(ctx context.Context) bool {
	v, _ := ctx.Value(permanentKey{}).(bool)
	return v
}

// CreateOptions Create 参数。
type CreateOptions struct {
	Overwrite bool  // 目标存在时覆盖（需 overwrite 权限）
	Size      int64 // 预计大小，-1 未知（用于配额预检与 pre-upload 事件）
	MkdirAll  bool  // 自动创建父目录
}

// CopyOptions Copy 参数。
type CopyOptions struct {
	Overwrite bool
	NoMerge   bool // 复制目录时拒绝同名目录。
	// Progress 每写入一段数据回调一次，参数为本次增量字节数。
	Progress func(n int64)
}

// Reader UserFS.Open 返回的读取器；Close 时发布 download 事件。
type Reader interface {
	io.ReadSeekCloser
	io.ReaderAt
	Info() FileInfo
}

// Writer UserFS.Create/OpenWriter 返回的写入器；Close 时完成 chown 并发布 upload 事件。
type Writer interface {
	io.Writer
	io.WriterAt
	// Close 完成写入。
	Close() error
	// Abort 放弃写入：新建的文件会被删除，不发布 upload 事件。
	Abort() error
	// Written 已写入字节数。
	Written() int64
}

// WalkFunc 遍历回调；返回 fs.SkipDir 跳过目录，fs.SkipAll 终止遍历。
type WalkFunc func(path string, info FileInfo, err error) error

// UserFS 面向一个主体的统一文件入口。路径均为虚拟路径（"/<mount_key>/<rel...>"）。
type UserFS interface {
	Principal() *Principal
	Meta() ReqMeta
	// Mounts 返回当前主体可见的挂载。
	Mounts(ctx context.Context) ([]MountView, error)
	Stat(ctx context.Context, path string) (FileInfo, error)
	ReadDir(ctx context.Context, path string) ([]FileInfo, error)
	Open(ctx context.Context, path string) (Reader, error)
	Create(ctx context.Context, path string, opts CreateOptions) (Writer, error)
	// OpenWriter 低层写入（SFTP / TUS）：flag 为 os.O_*，offset 为起始偏移。
	OpenWriter(ctx context.Context, path string, flag int, offset int64) (Writer, error)
	Mkdir(ctx context.Context, path string) error
	MkdirAll(ctx context.Context, path string) error
	Remove(ctx context.Context, path string) error
	RemoveAll(ctx context.Context, path string) error
	// Rename 移动/重命名到完整目标路径，目标已存在时返回 already_exists。
	Rename(ctx context.Context, from, to string) error
	Copy(ctx context.Context, src, dst string, opts CopyOptions) error
	// Chown 「权限归属」：把 path（recursive 时含子项）归属为当前用户 uid/gid。
	Chown(ctx context.Context, path string, recursive bool) error
	Chtimes(ctx context.Context, path string, atime, mtime time.Time) error
	// Resolve 解析虚拟路径到挂载与后端路径（已完成清洗；不做权限检查）。供需要直达后端的模块使用。
	Resolve(ctx context.Context, path string) (*Resolved, error)
	// Check 检查对 path 是否拥有权限 perm（write=true 时同时检查挂载只读）。
	Check(ctx context.Context, path string, perm Perm, write bool) error
}

// Resolved 虚拟路径解析结果。
type Resolved struct {
	VirtualPath string     // 真实完整虚拟路径（Scope 已展开）
	DisplayPath string     // 主体看到的路径
	Mount       *MountView // nil 表示虚拟目录（根目录或挂载的上级）
	Rel         string     // 挂载内相对路径（"" 为挂载根）
	BackendPath string     // 后端内路径
	Children    []string   // 虚拟目录的子项名称
}

// IsVirtual 是否为虚拟目录。
func (r *Resolved) IsVirtual() bool { return r.Mount == nil }
