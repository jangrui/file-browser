// Package archtest 用测试固化仓库约束。失败信息即规则说明，例外写在对应的白名单里。
package archtest

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	root       = "../.."
	modulePath = "filebrowser/internal/modules/"
)

// walk 遍历仓库内指定后缀的文件，跳过依赖、构建产物和本地运行数据。
func walk(t *testing.T, fn func(rel string, data []byte), suffixes ...string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".runtime", ".cache", "node_modules", "dist", "runtime", "output", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		if !slices.ContainsFunc(suffixes, func(s string) bool { return strings.HasSuffix(rel, s) }) {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fn(rel, data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// goSources 解析 internal 下的非测试 Go 文件。
func goSources(t *testing.T, fn func(rel string, file *ast.File)) {
	t.Helper()
	walk(t, func(rel string, data []byte) {
		if !strings.HasPrefix(rel, "internal/") || strings.HasSuffix(rel, "_test.go") {
			return
		}
		file, err := parser.ParseFile(token.NewFileSet(), rel, data, 0)
		if err != nil {
			t.Fatal(err)
		}
		fn(rel, file)
	}, ".go")
}

func calls(file *ast.File, fn func(pkgOrRecv ast.Expr, name string)) {
	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				fn(sel.X, sel.Sel.Name)
			}
		}
		return true
	})
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

func TestEveryModuleIsRegistered(t *testing.T) {
	registered := map[string]bool{}
	declared := map[string]bool{}
	goSources(t, func(rel string, file *ast.File) {
		if rel == "internal/modules/all/all.go" {
			calls(file, func(x ast.Expr, name string) {
				if id, ok := x.(*ast.Ident); ok && name == "New" {
					registered[id.Name] = true
				}
			})
			return
		}
		if !strings.HasPrefix(rel, "internal/modules/") {
			return
		}
		for _, decl := range file.Decls {
			f, ok := decl.(*ast.FuncDecl)
			if !ok || f.Recv != nil || f.Name.Name != "New" || f.Type.Results == nil {
				continue
			}
			if sel, ok := f.Type.Results.List[0].Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Module" && isIdent(sel.X, "core") {
				declared[strings.Split(rel, "/")[2]] = true
			}
		}
	})
	if len(declared) == 0 {
		t.Fatal("未发现任何模块，检查本测试的匹配条件")
	}
	for name := range declared {
		if !registered[name] {
			t.Errorf("模块 %s 未在 internal/modules/all/all.go 注册", name)
		}
	}
}

func TestModulesDoNotImportEachOther(t *testing.T) {
	goSources(t, func(rel string, file *ast.File) {
		if !strings.HasPrefix(rel, "internal/modules/") || strings.HasPrefix(rel, "internal/modules/all/") {
			return
		}
		self := strings.Split(rel, "/")[2]
		for _, imp := range file.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if other, ok := strings.CutPrefix(p, modulePath); ok && strings.Split(other, "/")[0] != self {
				t.Errorf("%s 直接引用了模块 %s：模块之间通过 app.Provide/Service 的接口或事件总线协作", rel, other)
			}
		}
	})
}

// 用户文件只能经 vfs.UserFS 访问。以下白名单是访问服务自身状态或做全量维护的代码。
func TestUserFilesGoThroughUserFS(t *testing.T) {
	rawBackend := []string{"internal/modules/trash/module.go", "internal/modules/quota/scan.go"}
	hostFS := []string{"internal/modules/sftpd/hostkey.go", "internal/modules/tus/temp.go", "internal/modules/tus/module.go"}
	banned := []string{"Open", "OpenFile", "OpenRoot", "Create", "CreateTemp", "ReadFile", "WriteFile", "ReadDir", "DirFS",
		"Stat", "Lstat", "Remove", "RemoveAll", "Rename", "Mkdir", "MkdirAll", "Link", "Symlink", "Truncate", "Chown", "Chmod"}
	goSources(t, func(rel string, file *ast.File) {
		if !strings.HasPrefix(rel, "internal/modules/") && !strings.HasPrefix(rel, "internal/httpapi/") {
			return
		}
		calls(file, func(x ast.Expr, name string) {
			if isIdent(x, "os") && slices.Contains(banned, name) && !slices.Contains(hostFS, rel) {
				t.Errorf("%s 调用了 os.%s：用户文件经 App.UserFS / App.UserFSFor 访问", rel, name)
			}
			if sel, ok := x.(*ast.SelectorExpr); ok && sel.Sel.Name == "VFS" && name == "Backend" && !slices.Contains(rawBackend, rel) {
				t.Errorf("%s 直接取用 VFS.Backend：这会绕过挂载范围、权限和配额检查", rel)
			}
		})
	})
}

func TestResponsesUseHTTPX(t *testing.T) {
	goSources(t, func(rel string, file *ast.File) {
		if strings.HasPrefix(rel, "internal/core/httpx/") {
			return
		}
		calls(file, func(x ast.Expr, name string) {
			if isIdent(x, "http") && name == "Error" {
				t.Errorf("%s 使用 http.Error：错误响应经 httpx.Error，保持 {error:{code,message}} 格式", rel)
			}
			if isIdent(x, "json") && name == "NewEncoder" {
				for _, imp := range file.Imports {
					if imp.Path.Value == `"net/http"` && strings.HasPrefix(rel, "internal/httpapi/") {
						t.Errorf("%s 直接编码响应：用 httpx.OK / httpx.JSON / httpx.NewList", rel)
						break
					}
				}
			}
		})
	})
}

func TestFrontendRequestsGoThroughClient(t *testing.T) {
	// upload.ts 只做 XMLHttpRequest 类型判断；PublicSharePage 是匿名分享页的流式上传。
	allowed := []string{"web/src/api/client.ts", "web/src/pages/PublicSharePage.tsx"}
	direct := regexp.MustCompile(`\bfetch\(|new XMLHttpRequest\b|\baxios\b`)
	walk(t, func(rel string, data []byte) {
		if strings.HasPrefix(rel, "web/src/") && !slices.Contains(allowed, rel) && direct.Match(data) {
			t.Errorf("%s 直接发起请求：经 web/src/api/client.ts 封装", rel)
		}
	}, ".ts", ".tsx")
}

func TestTypeScriptStaysStrict(t *testing.T) {
	for _, name := range []string{"web/tsconfig.app.json", "web/tsconfig.node.json"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			CompilerOptions struct {
				Strict bool `json:"strict"`
			} `json:"compilerOptions"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			t.Fatal(err)
		}
		if !cfg.CompilerOptions.Strict {
			t.Errorf("%s 必须保持 strict: true", name)
		}
	}
}

func TestGofmt(t *testing.T) {
	walk(t, func(rel string, data []byte) {
		out, err := format.Source(data)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
		} else if !bytes.Equal(out, data) {
			t.Errorf("%s 未经 gofmt 格式化", rel)
		}
	}, ".go")
}

func TestToolchainVersionsAgree(t *testing.T) {
	find := func(file, pattern string) string {
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(pattern).FindSubmatch(data)
		if m == nil {
			t.Fatalf("%s 中未找到 %s", file, pattern)
		}
		return string(m[1])
	}
	if mod, img := find("go.mod", `(?m)^go (\S+)$`), find("Dockerfile", `golang:([0-9.]+)`); mod != img {
		t.Errorf("Go 版本不一致：go.mod=%s Dockerfile=%s", mod, img)
	}
	if img, ci := find("Dockerfile", `node:(\d+)`), find(".github/workflows/image.yml", `node-version: '(\d+)'`); img != ci {
		t.Errorf("Node 版本不一致：Dockerfile=%s CI=%s", img, ci)
	}
}

func TestMarkdownRelativeLinks(t *testing.T) {
	link := regexp.MustCompile(`\]\(([^)\s]+)\)`)
	walk(t, func(rel string, data []byte) {
		for _, m := range link.FindAllStringSubmatch(string(data), -1) {
			target, _, _ := strings.Cut(m[1], "#")
			if target == "" || strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			if _, err := os.Stat(filepath.Join(root, filepath.Dir(rel), target)); err != nil {
				t.Errorf("%s 链接失效：%s", rel, m[1])
			}
		}
	}, ".md")
}

// 文档和部署样例只用保留地址（如 192.0.2.0/24、198.51.100.0/24），不写内网地址。
func TestNoPrivateAddressesInDocsAndDeploy(t *testing.T) {
	ipv4 := regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)
	walk(t, func(rel string, data []byte) {
		if !strings.HasSuffix(rel, ".md") && !strings.HasPrefix(rel, "deploy/") {
			return
		}
		for _, s := range ipv4.FindAllString(string(data), -1) {
			if a, err := netip.ParseAddr(s); err == nil && a.IsPrivate() {
				t.Errorf("%s 含内网地址 %s", rel, s)
			}
		}
	}, ".md", ".yml", ".yaml", ".example")
}

// 仓库是公开的：单位名、内部域名、人名、账号等不入库。禁词表本身同样敏感，只经
// FB_SENSITIVE_TERMS 传入（每行一个词，不区分大小写），用法见 docs/TESTING.md。
// 失败信息只给出位置和词的行号，不回显词本身，避免写进公开的构建日志。
func TestNoSensitiveTerms(t *testing.T) {
	var terms []string
	for _, line := range strings.Split(strings.TrimPrefix(os.Getenv("FB_SENSITIVE_TERMS"), "\ufeff"), "\n") {
		terms = append(terms, strings.ToLower(strings.TrimSpace(line)))
	}
	if !slices.ContainsFunc(terms, func(s string) bool { return s != "" }) {
		t.Skip("未设置 FB_SENSITIVE_TERMS")
	}
	// 只查会进入仓库的文件：已跟踪的，以及尚未忽略的新文件。
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	// 路径本身可能含词，报位置前打码。
	mask := func(path string) string {
		for _, term := range terms {
			if term != "" {
				path = regexp.MustCompile("(?i)"+regexp.QuoteMeta(term)).ReplaceAllString(path, "***")
			}
		}
		return path
	}
	check := func(where, text string) {
		text = strings.ToLower(text)
		for i, term := range terms {
			if term != "" && strings.Contains(text, term) {
				t.Errorf("%s 命中 FB_SENSITIVE_TERMS 第 %d 行的词", where, i+1)
			}
		}
	}
	for _, rel := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		shown := mask(rel)
		check("文件名 "+shown, rel)
		data, err := os.ReadFile(filepath.Join(root, rel))
		if os.IsNotExist(err) {
			continue // 工作区中已删除、尚未提交
		}
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			check(shown+":"+strconv.Itoa(i+1), line)
		}
	}
}
