package settings_test

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"filebrowser/internal/core/settings"
)

func TestConcurrentMasterKeyCreationIsAtomic(t *testing.T) {
	dir := t.TempDir()
	keys := make([][]byte, 16)
	errs := make([]error, 16)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func(i int) { defer wg.Done(); keys[i], errs[i] = settings.LoadMasterKey("", dir) }(i)
	}
	wg.Wait()
	for i := range keys {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if !bytes.Equal(keys[0], keys[i]) {
			t.Fatal("首次启动产生了不同主密钥")
		}
	}
	st, err := os.Stat(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("主密钥对其他用户可见: %v", st.Mode())
	}
}
