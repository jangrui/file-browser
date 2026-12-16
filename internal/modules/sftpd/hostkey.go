package sftpd

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
)

const defaultHostKeyName = "ssh_host_ed25519_key"

func (m *Module) buildSSHConfig() (*ssh.ServerConfig, error) {
	paths := append([]string(nil), m.hostKeyPaths...)
	if len(paths) == 0 {
		paths = []string{defaultHostKeyName}
	}

	cfg := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-FileBrowser",
		MaxAuthTries:  6,
	}
	for _, configured := range paths {
		path := resolveStatePath(m.app.Cfg.DataDir, configured)
		signer, err := loadOrCreateHostKey(path)
		if err != nil {
			return nil, fmt.Errorf("加载 SFTP 主机密钥 %s 失败: %w", path, err)
		}
		cfg.AddHostKey(signer)
	}

	cfg.PasswordCallback = m.passwordCallback
	cfg.PublicKeyCallback = m.publicKeyCallback
	cfg.VerifiedPublicKeyCallback = m.verifiedPublicKeyCallback
	return cfg, nil
}

func loadOrCreateHostKey(path string) (ssh.Signer, error) {
	if err := secureHostKeyFile(path); err == nil {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return ssh.ParsePrivateKey(data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(privateKey, "filebrowser SFTP host key")
	if err != nil {
		return nil, err
	}
	data := pem.EncodeToMemory(block)

	if err := publishHostKey(path, data); err != nil {
		return nil, err
	}
	if err := secureHostKeyFile(path); err != nil {
		return nil, err
	}
	existing, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(existing)
}

// publishHostKey 先完整写入同目录临时文件，再用硬链接原子发布。硬链接在目标
// 已存在时失败，因此多个实例并发初始化时不会覆盖，也不会读到半写文件。
func publishHostKey(path string, data []byte) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)

	if err := temp.Chmod(fileModeForHostKey()); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := io.Copy(temp, bytes.NewReader(data)); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Link(tempName, path); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

func secureHostKeyFile(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("主机密钥不是普通文件")
	}
	if err := os.Chmod(path, fileModeForHostKey()); err != nil {
		return fmt.Errorf("设置主机密钥权限: %w", err)
	}
	st, err = os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("主机密钥不是普通文件")
	}
	if st.Mode().Perm() != fileModeForHostKey() {
		return fmt.Errorf("主机密钥权限必须为 %#o，实际为 %#o", fileModeForHostKey(), st.Mode().Perm())
	}
	return nil
}

func fileModeForHostKey() os.FileMode { return 0o600 }
