package imap

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"

	"filebrowser/internal/vfs"
)

type attachment struct {
	Name string
	Data []byte
}

// parseMessage 先完整校验 MIME 和体积，再允许调用者写入文件。
func parseMessage(data []byte, maxBytes int64, maxAttachments int) ([]attachment, []string, error) {
	if int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("邮件超过大小上限")
	}
	message, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("邮件格式错误: %w", err)
	}
	from, err := mail.ParseAddressList(message.Header.Get("From"))
	if err != nil {
		return nil, nil, fmt.Errorf("发件人地址格式错误")
	}
	senders := make([]string, 0, len(from))
	for _, address := range from {
		senders = append(senders, strings.ToLower(address.Address))
	}
	var files []attachment
	seen := map[string]bool{}
	var total int64
	parts := 0
	var walk func(textproto.MIMEHeader, io.Reader, int) error
	walk = func(header textproto.MIMEHeader, reader io.Reader, depth int) error {
		parts++
		if depth > 8 || parts > 256 {
			return fmt.Errorf("MIME 嵌套或部件数超过上限")
		}
		mediaType, params, err := mime.ParseMediaType(header.Get("Content-Type"))
		if err != nil {
			if header.Get("Content-Type") != "" {
				return err
			}
			mediaType = "text/plain"
			params = map[string]string{}
		}
		if strings.HasPrefix(strings.ToLower(mediaType), "multipart/") {
			if params["boundary"] == "" {
				return fmt.Errorf("MIME 缺少 boundary")
			}
			mr := multipart.NewReader(reader, params["boundary"])
			for {
				part, err := mr.NextRawPart()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				err = walk(part.Header, part, depth+1)
				_ = part.Close()
				if err != nil {
					return err
				}
			}
		}
		_, disposition, err := mime.ParseMediaType(header.Get("Content-Disposition"))
		if err != nil && header.Get("Content-Disposition") != "" {
			return err
		}
		filename := disposition["filename"]
		if filename == "" {
			filename = params["name"]
		}
		if filename == "" {
			return nil
		}
		filename, err = new(mime.WordDecoder).DecodeHeader(filename)
		if err != nil {
			return err
		}
		if strings.ContainsAny(filename, "/\\") || strings.HasPrefix(filename, ".") {
			return fmt.Errorf("附件名包含路径或隐藏文件前缀")
		}
		if err := vfs.ValidateName(filename); err != nil {
			return err
		}
		if seen[filename] {
			return fmt.Errorf("邮件内附件重名")
		}
		seen[filename] = true
		if len(files) >= maxAttachments {
			return fmt.Errorf("附件数量超过上限")
		}
		switch strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding"))) {
		case "base64":
			reader = base64.NewDecoder(base64.StdEncoding, reader)
		case "quoted-printable":
			reader = quotedprintable.NewReader(reader)
		case "", "7bit", "8bit", "binary":
		default:
			return fmt.Errorf("不支持的附件传输编码")
		}
		content, err := io.ReadAll(io.LimitReader(reader, maxBytes-total+1))
		if err != nil {
			return err
		}
		total += int64(len(content))
		if total > maxBytes {
			return fmt.Errorf("附件总量超过上限")
		}
		files = append(files, attachment{Name: filename, Data: content})
		return nil
	}
	if err := walk(textproto.MIMEHeader(message.Header), message.Body, 0); err != nil {
		return nil, nil, err
	}
	return files, senders, nil
}
