package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfigRejectsUnsafeOrMistypedSettings(t *testing.T) {
	for _, change := range []func(*Config){
		func(c *Config) { c.Upload.MaxFileSize = -1 },
		func(c *Config) { c.Server.HTTP.TLSCert = "server.crt" },
		func(c *Config) { c.Server.HTTP.BaseURL = "javascript:alert(1)" },
		func(c *Config) { c.FS.Chown = "yes" },
	} {
		c := Default()
		change(c)
		if err := c.Normalize(); err == nil {
			t.Fatal("无效配置没有被拒绝")
		}
	}
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte("server:\n  http:\n    lisetn: ':8080'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("错误拼写被静默忽略")
	}
}

func TestEnvironmentOverridesAndByteSizes(t *testing.T) {
	c := Default()
	if err := ApplyEnv(c, []string{"FB_SERVER_HTTP_LISTEN=127.0.0.1:9999", "FB_UPLOAD_MAX_FILE_SIZE=5GB", "FB_SFTP_ENABLED=true"}); err != nil {
		t.Fatal(err)
	}
	if c.Server.HTTP.Listen != "127.0.0.1:9999" || c.Upload.MaxFileSize != 5*GB || !c.SFTP.Enabled {
		t.Fatalf("环境变量覆盖失败: %+v", c)
	}
}
