package imap

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/mail"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/vfs"
	imaplib "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (m *Module) execute(ctx context.Context, accountID, runID uint) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	run := Run{ID: runID, AccountID: accountID, Status: "running"}
	var executionError error
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	case <-ctx.Done():
		executionError = ctx.Err()
	}
	if executionError == nil {
		_ = m.app.DB.Model(&Run{}).Where("id = ?", runID).Update("status", "running").Error
		ran, err := m.app.Locker.WithLock(ctx, lockName(accountID), 30*time.Second, func(lockCtx context.Context) error {
			var account Account
			if err := m.app.DB.WithContext(lockCtx).First(&account, accountID).Error; err != nil {
				return err
			}
			return m.ingest(lockCtx, account, &run)
		})
		executionError = err
		if !ran && err == nil {
			run.Status = "skipped"
		}
	}
	if executionError != nil {
		run.Status = "failed"
		run.Error = executionError.Error()
	} else if run.Status != "skipped" {
		run.Status = "completed"
	}
	now := time.Now().UTC()
	run.FinishedAt = &now
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()
	if err := m.app.DB.WithContext(finishCtx).Model(&Run{}).Where("id = ?", runID).Updates(map[string]any{"status": run.Status, "error": run.Error, "messages": run.Messages, "attachments": run.Attachments, "bytes": run.Bytes, "finished_at": now}).Error; err != nil {
		m.app.Log.Error("保存邮件入库运行记录失败", "run_id", runID, "error", err)
	}
}

func (m *Module) connect(ctx context.Context, account Account) (*client.Client, func(), error) {
	credential, ok, err := m.app.Settings.Secret(account.PasswordRef)
	if err != nil {
		return nil, nil, err
	}
	if !ok || credential == "" {
		return nil, nil, errs.New(503, errs.CodeUnavailable, "邮箱凭据未配置")
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(account.Host, strconv.Itoa(account.Port)))
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	cleanup := func() { stop(); _ = conn.Close() }
	deadline := time.Now().Add(110 * time.Second)
	if when, ok := ctx.Deadline(); ok && when.Before(deadline) {
		deadline = when
	}
	_ = conn.SetDeadline(deadline)
	tlsConfig := &tls.Config{ServerName: account.Host, MinVersion: tls.VersionTLS12}
	var transport net.Conn = conn
	if account.TLSMode == "tls" {
		secure := tls.Client(conn, tlsConfig)
		if err := secure.HandshakeContext(ctx); err != nil {
			cleanup()
			return nil, nil, err
		}
		transport = secure
	}
	c, err := client.New(transport)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	if account.TLSMode == "starttls" {
		if err := c.StartTLS(tlsConfig); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("STARTTLS 失败: %w", err)
		}
	} else if account.TLSMode != "tls" {
		cleanup()
		return nil, nil, errs.BadRequest("禁止明文 IMAP")
	}
	if err := c.Login(account.Username, credential); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("邮箱认证失败: %w", err)
	}
	return c, cleanup, nil
}

func (m *Module) ingest(ctx context.Context, account Account, run *Run) error {
	user, err := m.app.Store.GetUser(ctx, account.UserID)
	if err != nil {
		return err
	}
	if !user.Active() {
		return errs.Forbidden("目标用户已禁用")
	}
	fsys, err := m.app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoSystem})
	if err != nil {
		return err
	}
	if err := fsys.Check(ctx, account.Destination, vfs.PermUpload|vfs.PermMkdir, true); err != nil {
		return err
	}
	c, cleanup, err := m.connect(ctx, account)
	if err != nil {
		return err
	}
	defer cleanup()
	status, err := c.Select(account.Mailbox, false)
	if err != nil {
		return err
	}
	if status.UidValidity == 0 || status.UidNext == 0 {
		return fmt.Errorf("邮箱未返回有效的 UIDVALIDITY/UIDNEXT")
	}
	if account.UIDValidity != status.UidValidity {
		account.UIDValidity = status.UidValidity
		account.LastUID = 0
		if err := m.app.DB.WithContext(ctx).Model(&Account{}).Where("id = ?", account.ID).Updates(map[string]any{"uid_validity": account.UIDValidity, "last_uid": 0}).Error; err != nil {
			return err
		}
	}
	highest := status.UidNext - 1
	if account.LastUID >= highest {
		return nil
	}
	upper := uint64(account.LastUID) + 2048
	if upper > uint64(highest) {
		upper = uint64(highest)
	}
	criteria := imaplib.NewSearchCriteria()
	criteria.Uid = new(imaplib.SeqSet)
	criteria.Uid.AddRange(account.LastUID+1, uint32(upper))
	uids, err := c.UidSearch(criteria)
	if err != nil {
		return err
	}
	if len(uids) > 2048 {
		return fmt.Errorf("邮箱返回的 UID 数量异常")
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	processed := 0
	for _, uid := range uids {
		if uid <= account.LastUID || uint64(uid) > upper {
			continue
		}
		if processed >= 16 {
			break
		}
		processed++
		var existing Message
		err := m.app.DB.WithContext(ctx).First(&existing, "account_id = ? AND uid_validity = ? AND uid = ?", account.ID, account.UIDValidity, uid).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			data, err := fetchMessage(c, uid, account.MaxMessageBytes)
			if err != nil {
				return fmt.Errorf("读取 UID %d: %w", uid, err)
			}
			if len(data) > 0 {
				files, senders, err := parseMessage(data, account.MaxMessageBytes, account.MaxAttachments)
				if err != nil {
					return fmt.Errorf("解析 UID %d: %w", uid, err)
				}
				if !senderAllowed(account.AllowedSenders, senders) {
					if err := m.checkpoint(ctx, account.ID, uid); err != nil {
						return err
					}
					continue
				}
				folder := path.Join(account.Destination, fmt.Sprintf("mail-%d-%d-%d", account.ID, account.UIDValidity, uid))
				bytesWritten, count, err := importAttachments(ctx, fsys, folder, files)
				if err != nil {
					return fmt.Errorf("保存 UID %d: %w", uid, err)
				}
				run.Attachments += count
				run.Bytes += bytesWritten
			}
			if err := m.app.DB.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&Message{AccountID: account.ID, UIDValidity: account.UIDValidity, UID: uid}).Error; err != nil {
				return err
			}
		}
		seq := new(imaplib.SeqSet)
		seq.AddNum(uid)
		if err := c.UidStore(seq, imaplib.FormatFlagsOp(imaplib.AddFlags, true), []interface{}{imaplib.SeenFlag}, nil); err != nil {
			return fmt.Errorf("标记 UID %d 已读失败: %w", uid, err)
		}
		if err := m.checkpoint(ctx, account.ID, uid); err != nil {
			return err
		}
		run.Messages++
	}
	if len(uids) == 0 {
		return m.checkpoint(ctx, account.ID, uint32(upper))
	}
	return nil
}
func (m *Module) checkpoint(ctx context.Context, id uint, uid uint32) error {
	return m.app.DB.WithContext(ctx).Model(&Account{}).Where("id = ? AND last_uid < ?", id, uid).Update("last_uid", uid).Error
}

func fetchMessage(c *client.Client, uid uint32, limit int64) ([]byte, error) {
	seq := new(imaplib.SeqSet)
	seq.AddNum(uid)
	section := &imaplib.BodySectionName{Peek: true}
	messages := make(chan *imaplib.Message, 1)
	done := make(chan error, 1)
	go func() {
		done <- c.UidFetch(seq, []imaplib.FetchItem{imaplib.FetchUid, imaplib.FetchRFC822Size, section.FetchItem()}, messages)
	}()
	var data []byte
	var readErr error
	for message := range messages {
		reader := message.GetBody(section)
		if reader == nil {
			readErr = fmt.Errorf("邮件正文缺失")
			continue
		}
		if message.Size > uint32(limit) {
			readErr = fmt.Errorf("邮件超过大小上限")
			continue
		}
		body, err := io.ReadAll(io.LimitReader(reader, limit+1))
		if err != nil {
			readErr = err
		} else if int64(len(body)) > limit {
			readErr = fmt.Errorf("邮件超过大小上限")
		} else {
			data = body
		}
	}
	if err := <-done; err != nil {
		return nil, err
	}
	return data, readErr
}
func senderAllowed(list string, senders []string) bool {
	if strings.TrimSpace(list) == "" {
		return true
	}
	if len(senders) != 1 {
		return false
	}
	for _, value := range strings.Split(list, ",") {
		address, err := mail.ParseAddress(strings.TrimSpace(value))
		if err == nil && strings.EqualFold(address.Address, senders[0]) {
			return true
		}
	}
	return false
}

func importAttachments(ctx context.Context, fsys vfs.UserFS, folder string, files []attachment) (total int64, count int, resultErr error) {
	created := []string{}
	defer func() {
		if resultErr != nil {
			cleanup, cancel := context.WithTimeout(vfs.WithPermanentDelete(context.WithoutCancel(ctx)), 5*time.Second)
			defer cancel()
			for _, name := range created {
				_ = fsys.Remove(cleanup, name)
			}
		}
	}()
	for _, file := range files {
		name := path.Join(folder, file.Name)
		if info, err := fsys.Stat(ctx, name); err == nil {
			if info.IsDir || info.Size != int64(len(file.Data)) {
				return total, count, errs.Conflict("入库目标已存在且内容不一致")
			}
			r, err := fsys.Open(ctx, name)
			if err != nil {
				return total, count, err
			}
			hash := sha256.New()
			_, readErr := io.Copy(hash, r)
			closeErr := r.Close()
			if readErr != nil {
				return total, count, readErr
			}
			if closeErr != nil {
				return total, count, closeErr
			}
			expected := sha256.Sum256(file.Data)
			if string(hash.Sum(nil)) != string(expected[:]) {
				return total, count, errs.Conflict("入库目标已被修改")
			}
			continue
		} else if !errs.IsCode(err, errs.CodeNotFound) {
			return total, count, err
		}
		w, err := fsys.Create(ctx, name, vfs.CreateOptions{Size: int64(len(file.Data)), MkdirAll: true})
		if err != nil {
			return total, count, err
		}
		if _, err := w.Write(file.Data); err != nil {
			_ = w.Abort()
			return total, count, err
		}
		if err := w.Close(); err != nil {
			_ = w.Abort()
			return total, count, err
		}
		created = append(created, name)
		total += int64(len(file.Data))
		count++
	}
	return total, count, nil
}
