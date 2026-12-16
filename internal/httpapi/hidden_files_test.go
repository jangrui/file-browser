package httpapi_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func (h *apiHarness) listNames(t *testing.T, token, endpoint, dir, extraQuery string) []string {
	t.Helper()
	rec := h.request(t, http.MethodGet, endpoint+"?path="+url.QueryEscape(dir)+extraQuery, token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("列目录 %s 失败 %d: %s", dir, rec.Code, rec.Body.String())
	}
	var response struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Total != len(response.Items) {
		t.Fatalf("%s 的 total=%d 与条目数 %d 不一致", dir, response.Total, len(response.Items))
	}
	names := make([]string, 0, len(response.Items))
	for _, item := range response.Items {
		names = append(names, item.Name)
	}
	sort.Strings(names)
	return names
}

func TestHiddenEntriesFollowShowHiddenSwitch(t *testing.T) {
	h, _, member := newHarness(t)
	token := h.login(t, member.Username)
	home := h.homePath(t, token)
	h.makeDir(t, token, home+"/sub")

	root := filepath.Join(h.app.Cfg.Storage.Root, "home", member.Username)
	for _, dir := range []string{".cache", ".ssh", "sub/.git"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{".bashrc", ".profile", "notes.txt", "sub/.env", "sub/data.csv"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		endpoint, dir, query, want string
	}{
		{"/api/v1/fs/list", home, "", "notes.txt,sub"},
		{"/api/v1/fs/list", home + "/sub", "", "data.csv"},
		{"/api/v1/fs/tree", home, "", "sub"},
		{"/api/v1/fs/list", home, "&show_hidden=1", ".bashrc,.cache,.profile,.ssh,notes.txt,sub"},
		{"/api/v1/fs/list", home + "/sub", "&show_hidden=true", ".env,.git,data.csv"},
		{"/api/v1/fs/tree", home, "&show_hidden=1", ".cache,.ssh,sub"},
		// 直接进入隐藏目录时，仍按开关过滤其内部条目
		{"/api/v1/fs/list", home + "/.ssh", "", ""},
	}
	for _, c := range cases {
		if got := strings.Join(h.listNames(t, token, c.endpoint, c.dir, c.query), ","); got != c.want {
			t.Fatalf("%s %s%s 期望 %q，实际 %q", c.endpoint, c.dir, c.query, c.want, got)
		}
	}

	// 按路径直接访问不受影响
	rec := h.request(t, http.MethodGet, "/api/v1/fs/stat?path="+url.QueryEscape(home+"/.bashrc"), token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("隐藏文件仍应可按路径访问，实际 %d: %s", rec.Code, rec.Body.String())
	}
}
