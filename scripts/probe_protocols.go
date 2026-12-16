//go:build ignore

// Package main 提供面向 filebrowser-test 的 SFTP 与 WebDAV 真实边界探针。
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type credentials struct {
	Admin struct {
		Username string `json:"username"`
		Password string `json:"password"`
	} `json:"admin"`
	LocalUsers map[string]userCredentials `json:"local_users"`
}

type userCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type check struct {
	Name     string `json:"name"`
	Status   string `json:"status"`
	Protocol string `json:"protocol,omitempty"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message,omitempty"`
}

type result struct {
	GeneratedAt     time.Time `json:"generated_at"`
	HTTPBaseURL     string    `json:"http_base_url"`
	SFTPAddress     string    `json:"sftp_address"`
	HostKeySHA256   string    `json:"host_key_sha256"`
	HostKeyVerified bool      `json:"host_key_verified"`
	QuotaRescan     string    `json:"quota_rescan"`
	Checks          []check   `json:"checks"`
	TestPaths       []string  `json:"test_paths"`
	LeftoverPaths   []string  `json:"leftover_paths"`
	CleanupErrors   []string  `json:"cleanup_errors,omitempty"`
	Passed          bool      `json:"passed"`
}

type loginResponse struct {
	Token string `json:"token"`
}

type errorResponse struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type trashList struct {
	Items []struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	} `json:"items"`
}

type protocolError struct {
	kind    string
	status  string
	code    string
	message string
}

func (e *protocolError) Error() string {
	return e.kind + " " + e.status + ": " + e.code
}

var safeMessage = regexp.MustCompile(`[\p{L}\p{N} _.,:/()\[\]"=\\-]+`)

func main() {
	baseURL := flag.String("base-url", "", "FileBrowser HTTP 基础地址")
	sftpAddr := flag.String("sftp", "", "SFTP 地址")
	credFile := flag.String("credentials", ".runtime/k3s/credentials.json", "凭据 JSON 路径")
	resultFile := flag.String("result", ".runtime/k3s/protocol-evidence.json", "证据 JSON 路径")
	expectedFingerprint := flag.String("expected-host-key-sha256", "", "期望的 SHA-256 主机公钥指纹")
	timeout := flag.Duration("timeout", 30*time.Second, "单请求超时")
	ownerName := flag.String("owner-username", "fb-transfer", "主测试用户用户名")
	otherName := flag.String("other-username", "fb-transfer-other", "另一用户用户名")
	flag.Parse()
	if strings.TrimSpace(*baseURL) == "" || strings.TrimSpace(*sftpAddr) == "" {
		fmt.Fprintln(os.Stderr, "请通过 --base-url 和 --sftp 指定测试端点")
		os.Exit(2)
	}

	credentials, err := loadCredentials(*credFile)
	if err != nil {
		fatal(err)
	}
	owner, ok := findUser(credentials.LocalUsers, *ownerName)
	if !ok {
		fatal(fmt.Errorf("缺少指定用户名的用户记录"))
	}
	other, ok := findUser(credentials.LocalUsers, *otherName)
	if !ok {
		fatal(fmt.Errorf("缺少指定用户名的用户记录"))
	}

	hostKey, fingerprint, hostErr := exchangeHostKey(*sftpAddr, *timeout)
	hostVerified := false
	if hostErr == nil {
		hostVerified = *expectedFingerprint == "" || strings.EqualFold(*expectedFingerprint, fingerprint)
	}
	result := &result{
		GeneratedAt:     time.Now().UTC(),
		HTTPBaseURL:     *baseURL,
		SFTPAddress:     *sftpAddr,
		HostKeySHA256:   fingerprint,
		HostKeyVerified: hostVerified,
	}

	if hostErr != nil {
		result.Checks = append(result.Checks, failed("sftp_host_key", "sftp", hostErr))
	} else {
		result.Checks = append(result.Checks, check{
			Name: "sftp_host_key", Status: "pass", Protocol: "sftp",
			Expected: *expectedFingerprint, Actual: fingerprint,
		})
	}

	rescanStatus, rescanErr := triggerRescan(*baseURL, credentials.Admin.Username, credentials.Admin.Password, *timeout)
	result.QuotaRescan = rescanStatus
	if rescanErr != nil {
		result.Checks = append(result.Checks, failed("quota_rescan", "http", rescanErr))
	} else {
		result.Checks = append(result.Checks, check{Name: "quota_rescan", Status: "pass", Protocol: "http", Actual: rescanStatus})
	}

	token, otherLoginErr := login(*baseURL, other.Username, other.Password, *timeout)
	if otherLoginErr == nil {
		result.Checks = append(result.Checks, check{Name: "other_login", Status: "pass", Protocol: "http", Actual: "200 OK"})
	} else {
		result.Checks = append(result.Checks, failed("other_login", "http", otherLoginErr))
	}
	trashOwner := map[string][]string{}
	leaf := "probe-" + hex.EncodeToString([]byte(fmt.Sprintf("%d", time.Now().UnixNano()))) + ".bin"
	privatePath := path.Join("/home", owner.Username, leaf)
	groupPath := path.Join("/groups", "filebrowser-test-group", leaf)

	fatalIf(result, "sftp_connect", func() error {
		if hostErr != nil {
			return hostErr
		}
		if !hostVerified {
			return fmt.Errorf("SFTP 主机指纹与期望值不一致")
		}
		client, err := dialSFTP(*sftpAddr, owner.Username, owner.Password, hostKey, *timeout)
		if err != nil {
			return err
		}
		defer client.Close()
		data := []byte("probe-first-" + leaf)
		file, openErr := client.OpenFile(privatePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if openErr != nil {
			return wrapSFTP(openErr)
		}
		if _, writeErr := file.Write(data); writeErr != nil {
			_ = file.Close()
			return wrapSFTP(writeErr)
		}
		if closeErr := file.Close(); closeErr != nil {
			return wrapSFTP(closeErr)
		}
		return nil
	})

	fatalIf(result, "sftp_offset_rewrite", func() error {
		client, err := dialSFTP(*sftpAddr, owner.Username, owner.Password, hostKey, *timeout)
		if err != nil {
			return err
		}
		defer client.Close()
		file, err := client.OpenFile(privatePath, os.O_WRONLY)
		if err != nil {
			return wrapSFTP(err)
		}
		defer file.Close()
		info, err := client.Stat(privatePath)
		if err != nil {
			return wrapSFTP(err)
		}
		if info.Size() != int64(len("probe-first-"+leaf)) {
			return fmt.Errorf("关闭后文件大小不符合首次写入结果")
		}
		writer, err := file.WriteAt([]byte("other-"), 6)
		if err != nil || writer != len("probe-second-"+leaf) {
			return wrapSFTP(err)
		}
		if closeErr := file.Close(); closeErr != nil {
			return wrapSFTP(closeErr)
		}
		infoAfter, statErr := client.Stat(privatePath)
		if statErr != nil {
			return wrapSFTP(statErr)
		}
		if infoAfter.Size() < int64(len("probe-first-"+leaf)) {
			return fmt.Errorf("offset rewrite visible stale size=%d", infoAfter.Size())
		}
		return nil
	})

	fatalIf(result, "sftp_owner_read", func() error {
		client, err := dialSFTP(*sftpAddr, owner.Username, owner.Password, hostKey, *timeout)
		if err != nil {
			return err
		}
		defer client.Close()
		if err != nil {
			return wrapSFTP(err)
		}
		if err = verifyRead(client, privatePath, "probe-other-"+leaf); err != nil {
			return wrapSFTP(err)
		}
		return nil
	})

	fatalIf(result, "sftp_other_private_denied", func() error {
		client, err := dialSFTP(*sftpAddr, other.Username, other.Password, hostKey, *timeout)
		if err != nil {
			return err
		}
		defer client.Close()
		_, err = client.Open(privatePath)
		if err == nil {
			return fmt.Errorf("意外打开了他人个人文件")
		}
		var denied *protocolError
		if !errors.As(wrapSFTP(err), &denied) || (denied.code != "ssh_fx_2" && denied.code != "ssh_fx_3") {
			return wrapSFTP(err)
		}
		return nil
	})

	fatalIf(result, "sftp_group_write", func() error {
		client, err := dialSFTP(*sftpAddr, owner.Username, owner.Password, hostKey, *timeout)
		if err != nil {
			return err
		}
		defer client.Close()
		file, err := client.OpenFile(groupPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return wrapSFTP(err)
		}
		if _, err = file.Write([]byte("group-" + leaf)); err != nil {
			_ = file.Close()
			return wrapSFTP(err)
		}
		return file.Close()
	})

	fatalIf(result, "sftp_group_other_rw", func() error {
		client, err := dialSFTP(*sftpAddr, other.Username, other.Password, hostKey, *timeout)
		if err != nil {
			return err
		}
		defer client.Close()
		if err = verifyRead(client, groupPath, "group-"+leaf); err != nil {
			return wrapSFTP(err)
		}
		file, err := client.OpenFile(groupPath, os.O_WRONLY)
		if err != nil {
			return wrapSFTP(err)
		}
		if _, err = file.WriteAt([]byte("shared"), 0); err != nil {
			_ = file.Close()
			return wrapSFTP(err)
		}
		return file.Close()
	})

	fatalIf(result, "sftp_public_denied", func() error {
		client, err := dialSFTP(*sftpAddr, owner.Username, owner.Password, hostKey, *timeout)
		if err != nil {
			return err
		}
		defer client.Close()
		_, err = client.OpenFile("/public/"+leaf, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err == nil {
			return fmt.Errorf("意外写入只读 public 路径")
		}
		var denied *protocolError
		if !errors.As(wrapSFTP(err), &denied) || denied.code != "ssh_fx_3" {
			return wrapSFTP(err)
		}
		return nil
	})

	fatalIf(result, "webdav_put_get", func() error {
		content := []byte("webdav-" + leaf)
		status, code, message, body, err := davRequest(*baseURL, "/dav"+privatePath, http.MethodPut, owner.Username, owner.Password, content, *timeout)
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			return &protocolError{kind: "HTTP", status: statusText(status), code: code, message: message}
		}
		status, code, message, body, err = davRequest(*baseURL, "/dav"+privatePath, http.MethodGet, owner.Username, owner.Password, nil, *timeout)
		if err != nil {
			return err
		}
		if status != http.StatusOK || !bytes.Equal(body, content) {
			return &protocolError{kind: "HTTP", status: statusText(status), code: code, message: message}
		}
		return nil
	})

	fatalIf(result, "webdav_other_private_denied", func() error {
		if token == "" {
			return fmt.Errorf("另一用户登录失败，无法执行检查")
		}
		status, code, message, _, err := davRequest(*baseURL, "/dav"+privatePath, http.MethodGet, other.Username, other.Password, nil, *timeout)
		if err != nil {
			return err
		}
		if status != http.StatusForbidden && status != http.StatusNotFound {
			return &protocolError{kind: "HTTP", status: statusText(status), code: code, message: message}
		}
		return nil
	})

	result.TestPaths = []string{privatePath, groupPath}
	result.LeftoverPaths = append([]string{}, result.TestPaths...)
	cleanup(result, *baseURL, *sftpAddr, owner, hostKey, token, privatePath, groupPath, trashOwner, *timeout)
	result.Passed = allPassed(result)
	if err = writeJSON(*resultFile, result); err != nil {
		fatal(err)
	}
}

func loadCredentials(name string) (*credentials, error) {
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var value credentials
	if err = json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

func findUser(users map[string]userCredentials, username string) (userCredentials, bool) {
	for _, value := range users {
		if value.Username == username {
			return value, true
		}
	}
	return userCredentials{}, false
}

func exchangeHostKey(address string, timeout time.Duration) (ssh.PublicKey, string, error) {
	conn, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		return nil, "", err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	var observedKey ssh.PublicKey
	config := &ssh.ClientConfig{
		Auth: []ssh.AuthMethod{},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if key != nil {
				observedKey = key
			}
			return nil
		},
		Timeout: timeout,
	}
	clientConn, _, requests, err := ssh.NewClientConn(conn, address, config)
	if err != nil {
		if observedKey != nil {
			return observedKey, fingerprintSHA256(observedKey), nil
		}
		return nil, "", sanitizeError("sftp", err)
	}
	go ssh.DiscardRequests(requests)
	_ = clientConn.Close()
	return observedKey, fingerprintSHA256(observedKey), nil
}

func dialSFTP(address, username, password string, hostKey ssh.PublicKey, timeout time.Duration) (*sftp.Client, error) {
	conn, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(2 * timeout))
	config := &ssh.ClientConfig{
		User: username,
		Auth: []ssh.AuthMethod{ssh.Password(password)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if key == nil || hostKey == nil || fingerprintSHA256(key) != fingerprintSHA256(hostKey) {
				return fmt.Errorf("SFTP 主机公钥在连接间发生变化")
			}
			return nil
		},
		Timeout: timeout,
	}
	clientConn, channels, requests, err := ssh.NewClientConn(conn, address, config)
	if err != nil {
		_ = conn.Close()
		return nil, sanitizeError("sftp", err)
	}
	client := ssh.NewClient(clientConn, channels, requests)
	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		_ = client.Close()
		return nil, sanitizeError("sftp", err)
	}
	return sftpClient, nil
}

func verifyRead(client *sftp.Client, name, expected string) error {
	file, err := client.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if int(info.Size()) < len(expected) {
		return fmt.Errorf("文件长度小于期望内容")
	}
	data := make([]byte, len(expected))
	readOffset := int64(0)
	for readOffset < int64(len(data)) {
		end := min(readOffset+int64(1024), int64(len(data)))
		n, readErr := file.ReadAt(data[readOffset:end], readOffset)
		readOffset += int64(n)
		if readErr != nil {
			return fmt.Errorf("read offset=%d n=%d: %w", readOffset, n, readErr)
		}
	}
	actual := string(data)
	if actual != expected {
		return fmt.Errorf("read mismatch prefix=%q length=%d expected_length=%d", actual[:min(8, len(actual))], len(actual), len(expected))
	}
	return nil
}

func login(baseURL, username, password string, timeout time.Duration) (string, error) {
	payload, _ := json.Marshal(map[string]string{"username": username, "password": password})
	request, err := http.NewRequest(http.MethodPost, strings.TrimRight(baseURL, "/")+"/api/v1/auth/login", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Requested-With", "XMLHttpRequest")
	response, err := doRequest(request, timeout)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", parseHTTPError(response)
	}
	var value loginResponse
	if err = json.NewDecoder(response.Body).Decode(&value); err != nil {
		return "", err
	}
	if value.Token == "" {
		return "", fmt.Errorf("登录响应缺少 token")
	}
	return value.Token, nil
}

func triggerRescan(baseURL, username, password string, timeout time.Duration) (string, error) {
	token, err := login(baseURL, username, password, timeout)
	if err != nil {
		return "", err
	}
	request, err := http.NewRequest(http.MethodPost, strings.TrimRight(baseURL, "/")+"/api/v1/admin/quota/rescan", nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-Requested-With", "XMLHttpRequest")
	response, err := doRequest(request, timeout)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", parseHTTPError(response)
	}
	return statusText(response.StatusCode), nil
}

func davRequest(baseURL, rawPath, method, username, password string, body []byte, timeout time.Duration) (int, string, string, []byte, error) {
	request, err := http.NewRequest(method, strings.TrimRight(baseURL, "/")+rawPath, bytes.NewReader(body))
	if err != nil {
		return 0, "", "", nil, err
	}
	request.SetBasicAuth(username, password)
	if body != nil {
		request.Header.Set("Content-Type", "application/octet-stream")
	}
	response, err := doRequest(request, timeout)
	if err != nil {
		return 0, "", "", nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return response.StatusCode, "", "", nil, err
	}
	code, message := parseErrorBody(data)
	return response.StatusCode, code, message, data, nil
}

func doRequest(request *http.Request, timeout time.Duration) (*http.Response, error) {
	transport := &http.Transport{Proxy: nil}
	client := &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return client.Do(request)
}

func parseHTTPError(response *http.Response) error {
	data, _ := io.ReadAll(response.Body)
	code, message := parseErrorBody(data)
	return &protocolError{kind: "HTTP", status: statusText(response.StatusCode), code: code, message: message}
}

func parseErrorBody(data []byte) (string, string) {
	var value errorResponse
	if err := json.Unmarshal(data, &value); err != nil || value.Error.Code == "" {
		return "unknown", ""
	}
	return value.Error.Code, safeMessageString(value.Error.Message)
}

func cleanup(result *result, baseURL, sftpAddr string, owner userCredentials, hostKey ssh.PublicKey, token, privatePath, groupPath string, trashOwner map[string][]string, timeout time.Duration) {
	if token != "" {
		collectTrash(result, baseURL, token, privatePath, trashOwner, timeout)
	}
	client, err := dialSFTP(sftpAddr, owner.Username, owner.Password, hostKey, timeout)
	if err != nil {
		result.CleanupErrors = append(result.CleanupErrors, "sftp cleanup: "+err.Error())
		return
	}
	defer client.Close()
	for _, name := range []string{privatePath, groupPath} {
		if err = client.Remove(name); err == nil {
			removeLeftover(result, name)
			continue
		}
		result.CleanupErrors = append(result.CleanupErrors, "sftp remove "+name+": "+wrapSFTP(err).Error())
	}
	if token == "" {
		return
	}
	collectTrash(result, baseURL, token, privatePath, trashOwner, timeout)
	if ids := trashOwner[privatePath]; len(ids) > 0 {
		deleteTrash(result, baseURL, token, ids, timeout)
		for _, id := range ids {
			_ = id
		}
		removeLeftover(result, privatePath)
	}
}

func collectTrash(result *result, baseURL, token, privatePath string, trashOwner map[string][]string, timeout time.Duration) {
	request, err := http.NewRequest(http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/v1/trash?page_size=1000", nil)
	if err != nil {
		result.CleanupErrors = append(result.CleanupErrors, err.Error())
		return
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := doRequest(request, timeout)
	if err != nil {
		result.CleanupErrors = append(result.CleanupErrors, "trash list: "+err.Error())
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		result.CleanupErrors = append(result.CleanupErrors, "trash list: "+parseHTTPError(response).Error())
		return
	}
	var value trashList
	if err = json.NewDecoder(response.Body).Decode(&value); err != nil {
		result.CleanupErrors = append(result.CleanupErrors, "trash decode: "+err.Error())
		return
	}
	ids := make([]string, 0)
	for _, item := range value.Items {
		if item.Path == privatePath {
			ids = append(ids, item.ID)
		}
	}
	trashOwner[privatePath] = ids
}

func deleteTrash(result *result, baseURL, token string, ids []string, timeout time.Duration) {
	payload, _ := json.Marshal(map[string][]string{"ids": ids})
	request, err := http.NewRequest(http.MethodDelete, strings.TrimRight(baseURL, "/")+"/api/v1/trash", bytes.NewReader(payload))
	if err != nil {
		result.CleanupErrors = append(result.CleanupErrors, err.Error())
		return
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Requested-With", "XMLHttpRequest")
	response, err := doRequest(request, timeout)
	if err != nil {
		result.CleanupErrors = append(result.CleanupErrors, "trash delete: "+err.Error())
		return
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		result.CleanupErrors = append(result.CleanupErrors, "trash delete: "+parseHTTPError(response).Error())
	}
}

func removeLeftover(result *result, name string) {
	for index, path := range result.LeftoverPaths {
		if path == name {
			result.LeftoverPaths = append(result.LeftoverPaths[:index], result.LeftoverPaths[index+1:]...)
			return
		}
	}
}

func fingerprintSHA256(key ssh.PublicKey) string {
	sum := sha256.Sum256(key.Marshal())
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

func wrapSFTP(err error) error {
	if err == nil {
		return nil
	}
	var status *sftp.StatusError
	if !errors.As(err, &status) {
		if errors.Is(err, os.ErrNotExist) {
			return &protocolError{kind: "SFTP", status: "SSH_FX_NO_SUCH_FILE(2)", code: "ssh_fx_2"}
		}
		if errors.Is(err, os.ErrPermission) {
			return &protocolError{kind: "SFTP", status: "SSH_FX_PERMISSION_DENIED(3)", code: "ssh_fx_3"}
		}
		return sanitizeError("sftp", err)
	}
	name := fmt.Sprintf("SSH_FX_%d", status.Code)
	switch status.Code {
	case 2:
		name = "SSH_FX_NO_SUCH_FILE"
	case 3:
		name = "SSH_FX_PERMISSION_DENIED"
	}
	return &protocolError{kind: "SFTP", status: name, code: fmt.Sprintf("ssh_fx_%d", status.Code)}
}

func sanitizeError(kind string, err error) error {
	message := safeMessageString(err.Error())
	code := kind + "_error"
	status := kind + "_error"
	var netErr net.Error
	if errors.As(err, &netErr) {
		status = "timeout"
	}
	return &protocolError{kind: kind, status: status, code: code, message: message}
}

func safeMessageString(value string) string {
	return strings.TrimSpace(safeMessage.FindString(strings.ReplaceAll(value, "\n", " ")))
}

func statusText(status int) string {
	return fmt.Sprintf("%d %s", status, http.StatusText(status))
}

func failed(name, protocol string, err error) check {
	value := check{Name: name, Status: "fail", Protocol: protocol}
	var protocolErr *protocolError
	if errors.As(err, &protocolErr) {
		value.Actual = protocolErr.status
		value.Code = protocolErr.code
		value.Message = protocolErr.message
		return value
	}
	value.Actual = "error"
	value.Message = safeMessageString(err.Error())
	return value
}

func fatalIf(result *result, name string, work func() error) {
	if err := work(); err != nil {
		protocol := "sftp"
		if strings.HasPrefix(name, "webdav_") || name == "quota_rescan" {
			protocol = "webdav"
			if name == "quota_rescan" {
				protocol = "http"
			}
		}
		result.Checks = append(result.Checks, failed(name, protocol, err))
		return
	}
	protocol := "sftp"
	if strings.HasPrefix(name, "webdav_") {
		protocol = "webdav"
	}
	if name == "quota_rescan" {
		protocol = "http"
	}
	result.Checks = append(result.Checks, check{Name: name, Status: "pass", Protocol: protocol})
}

func allPassed(result *result) bool {
	for _, item := range result.Checks {
		if item.Status != "pass" {
			return false
		}
	}
	return len(result.Checks) > 0 && len(result.CleanupErrors) == 0
}

func writeJSON(name string, value any) error {
	if err := os.MkdirAll(path.Dir(name), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(name, data, 0o600)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, sanitizeError("probe", err))
	os.Exit(1)
}
