package icap

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type memoryReadSeekCloser struct {
	*strings.Reader
}

func (memoryReadSeekCloser) Close() error { return nil }

func testCandidate(t *testing.T, body string) vfs.UploadCandidate {
	t.Helper()
	return vfs.UploadCandidate{
		Principal:   &vfs.Principal{UserID: 7},
		Meta:        vfs.ReqMeta{Protocol: vfs.ProtoHTTP},
		VirtualPath: "/home/member/test.txt",
		Size:        int64(len(body)),
		Open: func(context.Context) (io.ReadSeekCloser, error) {
			return memoryReadSeekCloser{strings.NewReader(body)}, nil
		},
	}
}

func testDial(t *testing.T, response string) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	return func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 64<<10)
			_, _ = server.Read(buf)
			_, _ = io.WriteString(server, response)
		}()
		return client, nil
	}
}

func TestCandidateRejectsWhenEnabledWithoutURL(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	module.setConfigForTest(settings{
		Enabled: true, TimeoutSeconds: 1, MaxBytes: 1024, RequireClean: true, BlockOnError: true,
	}, nil)

	err := module.validateCandidate(context.Background(), testCandidate(t, "content"))
	if !errs.IsCode(err, "icap_unavailable") {
		t.Fatalf("未配置 ICAP 必须拒绝发布，得到 %v", err)
	}
}

func TestCandidateRejectsConnectionFailure(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	module.setConfigForTest(settings{
		Enabled: true, URL: "icap://scanner.example/avscan", TimeoutSeconds: 1,
		MaxBytes: 1024, RequireClean: true, BlockOnError: true,
	}, func(context.Context, string, string) (net.Conn, error) {
		return nil, io.ErrUnexpectedEOF
	})

	err := module.validateCandidate(context.Background(), testCandidate(t, "content"))
	if !errs.IsCode(err, "icap_unavailable") {
		t.Fatalf("ICAP 连接失败必须拒绝发布，得到 %v", err)
	}
}

func TestCandidateHonorsScanVerdict(t *testing.T) {
	tests := []struct {
		name     string
		response string
		wantCode string
	}{
		{
			name:     "clean",
			response: "ICAP/1.0 204 No Content\r\n\r\n",
		},
		{
			name: "infected",
			response: "ICAP/1.0 200 OK\r\n" +
				"X-Infection-Found: Type=0; Resolution=2; Threat=EICAR-Test\r\n" +
				"Encapsulated: res-body=0\r\n\r\n",
			wantCode: errs.CodeRejected,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := coretest.New(t)
			module := &Module{}
			if err := module.Init(app); err != nil {
				t.Fatal(err)
			}
			module.setConfigForTest(settings{
				Enabled: true, URL: "icap://scanner.example/avscan", TimeoutSeconds: 1,
				MaxBytes: 1024, RequireClean: true, BlockOnError: true,
			}, testDial(t, tt.response))

			err := module.validateCandidate(context.Background(), testCandidate(t, "content"))
			if tt.wantCode == "" && err != nil {
				t.Fatalf("干净候选不应拒绝：%v", err)
			}
			if tt.wantCode != "" && !errs.IsCode(err, tt.wantCode) {
				t.Fatalf("扫描判定未正确拒绝：%v", err)
			}
		})
	}
}

func TestCandidateRejectsOversizedOrUnreadableContent(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	module.setConfigForTest(settings{
		Enabled: true, URL: "icap://scanner.example/avscan", TimeoutSeconds: 1,
		MaxBytes: 4, RequireClean: true, BlockOnError: true,
	}, nil)

	if err := module.validateCandidate(context.Background(), testCandidate(t, "oversized")); !errs.IsCode(err, errs.CodeTooLarge) {
		t.Fatalf("超限候选必须拒绝，得到 %v", err)
	}
	candidate := testCandidate(t, "ok")
	candidate.Open = func(context.Context) (io.ReadSeekCloser, error) { return nil, io.ErrClosedPipe }
	if err := module.validateCandidate(context.Background(), candidate); !errs.IsCode(err, "icap_unavailable") {
		t.Fatalf("候选流打开失败必须拒绝，得到 %v", err)
	}
}

func TestVFSOverwriteRejectedByICAPKeepsOldFileAndCleansStage(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	user := &store.User{Username: "icapuser", Role: store.RoleUser, Status: store.StatusActive, Permissions: "*"}
	if err := app.Store.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	fs, err := app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	virtualPath := "/home/icapuser/report.txt"
	writeCandidateFile(t, fs, virtualPath, "old-safe")
	module.setConfigForTest(settings{
		Enabled: true, URL: "icap://scanner.example/avscan", TimeoutSeconds: 1,
		MaxBytes: 1024, RequireClean: true, BlockOnError: true,
	}, testDial(t, "ICAP/1.0 204 No Content\r\n\r\n"))

	writer, err := fs.Create(ctx, virtualPath, vfs.CreateOptions{Overwrite: true, Size: 8})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "new-virus"); err != nil {
		_ = writer.Abort()
		t.Fatal(err)
	}
	module.setConfigForTest(settings{
		Enabled: true, URL: "icap://scanner.example/avscan", TimeoutSeconds: 1,
		MaxBytes: 1024, RequireClean: true, BlockOnError: true,
	}, testDial(t,
		"ICAP/1.0 200 OK\r\n"+
			"X-Infection-Found: Type=0; Resolution=2; Threat=EICAR-Test\r\n"+
			"Encapsulated: res-body=0\r\n\r\n",
	))
	if err := writer.Close(); !errs.IsCode(err, errs.CodeRejected) {
		t.Fatalf("ICAP 威胁判定必须拒绝发布，得到 %v", err)
	}
	if got := readCandidateFile(t, fs, virtualPath); got != "old-safe" {
		t.Fatalf("拒绝发布后旧文件被破坏：%q", got)
	}
	entries, err := os.ReadDir(filepath.Join(app.Cfg.Storage.Root, "home", user.Username))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".filebrowser-upload-") {
			t.Fatalf("校验失败后暂存文件未清理：%s", entry.Name())
		}
	}
}

func writeCandidateFile(t *testing.T, fs vfs.UserFS, virtualPath, body string) {
	t.Helper()
	writer, err := fs.Create(context.Background(), virtualPath, vfs.CreateOptions{Overwrite: true, MkdirAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, body); err != nil {
		_ = writer.Abort()
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func readCandidateFile(t *testing.T, fs vfs.UserFS, virtualPath string) string {
	t.Helper()
	reader, err := fs.Open(context.Background(), virtualPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
