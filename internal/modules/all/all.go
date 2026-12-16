// Package all 定义模块装配顺序；功能模块通过 core 扩展点通信。
package all

import (
	"filebrowser/internal/core"
	"filebrowser/internal/modules/apikey"
	"filebrowser/internal/modules/audit"
	"filebrowser/internal/modules/cluster"
	"filebrowser/internal/modules/dataexchange"
	"filebrowser/internal/modules/events"
	"filebrowser/internal/modules/icap"
	"filebrowser/internal/modules/imap"
	"filebrowser/internal/modules/mfa"
	"filebrowser/internal/modules/oidc"
	"filebrowser/internal/modules/pgp"
	"filebrowser/internal/modules/quota"
	"filebrowser/internal/modules/s3fs"
	"filebrowser/internal/modules/search"
	"filebrowser/internal/modules/security"
	"filebrowser/internal/modules/sftpd"
	"filebrowser/internal/modules/share"
	"filebrowser/internal/modules/tasks"
	"filebrowser/internal/modules/thumb"
	"filebrowser/internal/modules/trash"
	"filebrowser/internal/modules/tus"
	"filebrowser/internal/modules/webdav"
	"filebrowser/internal/modules/wopi"
)

// Modules 返回按初始化顺序注册的全部功能模块。
func Modules() []core.Module {
	return []core.Module{
		s3fs.New(), security.New(), audit.New(), mfa.New(), apikey.New(), oidc.New(),
		quota.New(), trash.New(), tus.New(), dataexchange.New(), share.New(), tasks.New(), search.New(), thumb.New(),
		icap.New(), pgp.New(), wopi.New(), events.New(), imap.New(), cluster.New(), sftpd.New(), webdav.New(),
	}
}
