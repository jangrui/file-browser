package tus

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"strings"
)

// tempStore 把临时分片限制在共享上传目录内。TUS 临时数据不是用户虚拟文件，
// 仍必须拒绝数据库字段被篡改成目录穿越路径。
type tempStore struct {
	root *os.Root
}

func openTempStore(dir string) (*tempStore, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &tempStore{root: root}, nil
}

func (s *tempStore) close() error {
	if s == nil || s.root == nil {
		return nil
	}
	return s.root.Close()
}

func safeTempName(name string) error {
	if name == "" || name == "." || name == ".." || len(name) > 128 ||
		strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return errors.New("上传临时文件名无效")
	}
	return nil
}

func (s *tempStore) create(name string) (*os.File, error) {
	if err := safeTempName(name); err != nil {
		return nil, err
	}
	return s.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

func (s *tempStore) openWrite(name string) (*os.File, error) {
	if err := safeTempName(name); err != nil {
		return nil, err
	}
	return s.root.OpenFile(name, os.O_WRONLY, 0o600)
}

func (s *tempStore) openRead(name string) (*os.File, error) {
	if err := safeTempName(name); err != nil {
		return nil, err
	}
	return s.root.Open(name)
}

func (s *tempStore) remove(name string) error {
	if err := safeTempName(name); err != nil {
		return err
	}
	err := s.root.Remove(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func randomID(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashFor(alg string) (hash.Hash, error) {
	switch strings.ToLower(strings.TrimSpace(alg)) {
	case "sha1":
		return sha1.New(), nil
	case "sha256":
		return sha256.New(), nil
	case "crc32":
		return crc32.NewIEEE(), nil
	default:
		return nil, errors.New("不支持的校验和算法")
	}
}

func (s *tempStore) digest(name, alg string, offset, count int64) (string, error) {
	if offset < 0 || count < 0 {
		return "", errors.New("校验范围无效")
	}
	f, err := s.openRead(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	h, err := hashFor(alg)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(h, io.LimitReader(f, count))
	if err != nil {
		return "", err
	}
	if n != count {
		return "", io.ErrUnexpectedEOF
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var errCapacityStatUnsupported = errors.New("临时目录容量不可检测")

func (s *tempStore) availableSpace() (int64, error) {
	if s == nil || s.root == nil {
		return 0, errCapacityStatUnsupported
	}
	return statAvailableSpace(s.root.Name())
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	// A blocking body read may return bytes after the lease disappears. Discard
	// that read so a stale writer cannot append after a new lock holder starts.
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	return n, err
}
