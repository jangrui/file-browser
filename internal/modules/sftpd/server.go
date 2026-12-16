package sftpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"filebrowser/internal/vfs"
)

func (m *Module) serveConn(ctx context.Context, conn net.Conn) error {
	handshakeTimeout := m.handshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultHandshakeTimeout
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	serverConn, channels, requests, err := ssh.NewServerConn(conn, m.sshConfig)
	if err != nil {
		return fmt.Errorf("SSH 握手或认证失败: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	defer serverConn.Close()
	go ssh.DiscardRequests(requests)

	meta := vfs.ReqMeta{
		Protocol:  vfs.ProtoSFTP,
		IP:        remoteHost(conn.RemoteAddr()),
		UserAgent: string(serverConn.ClientVersion()),
		SessionID: uuid.NewString(),
	}
	access, err := m.newSessionAccess(ctx, meta, serverConn.Permissions)
	if err != nil {
		return fmt.Errorf("建立 SFTP 会话失败: %w", err)
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go m.watchSession(watchCtx, access, func() {
		_ = serverConn.Close()
	})

	for newChannel := range channels {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "仅支持 session 通道")
			continue
		}
		channel, reqs, err := newChannel.Accept()
		if err != nil {
			continue
		}
		if err := m.serveSession(ctx, channel, reqs, access); err != nil && ctx.Err() == nil {
			return err
		}
	}
	return nil
}

func (m *Module) serveSession(ctx context.Context, channel ssh.Channel, requests <-chan *ssh.Request, access *sessionAccess) error {
	for req := range requests {
		if req.Type != "subsystem" {
			_ = req.Reply(false, nil)
			continue
		}
		var payload struct {
			Name string
		}
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil || payload.Name != "sftp" {
			_ = req.Reply(false, nil)
			continue
		}
		if err := req.Reply(true, nil); err != nil {
			return err
		}
		requestServer := sftp.NewRequestServer(channel, sftp.Handlers{
			FileGet:  &requestHandlers{access: access, sessionContext: ctx},
			FilePut:  &requestHandlers{access: access, sessionContext: ctx},
			FileCmd:  &requestHandlers{access: access, sessionContext: ctx},
			FileList: &requestHandlers{access: access, sessionContext: ctx},
		}, sftp.WithStartDirectory("/"))
		err := requestServer.Serve()
		_ = requestServer.Close()
		_ = channel.Close()
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		return err
	}
	_ = channel.Close()
	return nil
}
