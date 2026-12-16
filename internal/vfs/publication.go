package vfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"filebrowser/internal/core/errs"
)

type publicationReceiptKey struct{}

type publicationReceipt struct {
	token         string
	beforePublish func(context.Context, string) error
}

// WithPublicationReceipt 为此写入关联服务端凭证。暂存写入在校验后、原子发布前记录目标将继承的标识。
func WithPublicationReceipt(ctx context.Context, token string, beforePublish func(context.Context, string) error) context.Context {
	return context.WithValue(ctx, publicationReceiptKey{}, publicationReceipt{token, beforePublish})
}

// PublicationToken 返回对象后端写入元数据时所需的发布标识。
func PublicationToken(ctx context.Context) string {
	receipt, _ := ctx.Value(publicationReceiptKey{}).(publicationReceipt)
	return receipt.token
}

func publicationID(r *Resolved, info FileInfo) string {
	id := info.PublicationID
	if strings.HasPrefix(id, "local:") {
		// 本地文件号只在同一个存储内有意义。绑定解析后的存储和目标路径。
		digest := sha256.Sum256([]byte(fmt.Sprintf("%d/%s/%s/%s", r.Mount.StorageID, r.Mount.Root, r.BackendPath, id)))
		return hex.EncodeToString(digest[:])
	}
	return id
}

// VerifyPublication 在当前的写入权限和挂载范围内核验目标文件。凭证与摘要都匹配时才认定已发布。
func VerifyPublication(ctx context.Context, fs UserFS, path, receipt, digest string, size int64) (bool, error) {
	u, ok := fs.(*userFS)
	if !ok || receipt == "" || digest == "" {
		return false, nil
	}
	r, err := u.Resolve(ctx, path)
	if err != nil {
		return false, err
	}
	if err := u.writable(r); err != nil {
		return false, err
	}
	if err := u.check(r, PermUpload, true); err != nil {
		return false, err
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return false, err
	}
	matches := func() (bool, error) {
		info, err := be.Stat(ctx, r.BackendPath)
		if errs.IsCode(err, errs.CodeNotFound) {
			return false, nil
		}
		return err == nil && !info.IsSymlink && !info.IsDir && info.Size == size && publicationID(r, info) == receipt, err
	}
	if matched, err := matches(); !matched || err != nil {
		return matched, err
	}
	reader, err := be.Open(ctx, r.BackendPath)
	if err != nil {
		return false, err
	}
	defer reader.Close()
	hash := sha256.New()
	n, err := CopyStream(ctx, hash, io.LimitReader(reader, size+1), nil)
	if err != nil || n != size || hex.EncodeToString(hash.Sum(nil)) != digest {
		return false, err
	}
	return matches()
}
