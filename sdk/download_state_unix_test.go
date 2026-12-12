//go:build !windows

package sdk

import (
	"os"
	"path/filepath"
	"testing"
)

// 就地写省掉了「复制到目标目录」这一步，但成品权限不能因此放宽：
// 即使在全局 umask 很宽松的默认值下，下载产物也必须保持 owner-only。
func TestInplaceDownloadFileRemainsPrivate(t *testing.T) {
	isolateDownloadCache(t)
	content := []byte("private payload")
	server, _ := rangeBlobServer(t, content, false, nil)
	defer server.Close()

	qc := quarkClientFor(t, server)
	destination := filepath.Join(t.TempDir(), "private.bin")
	if err := qc.DownloadFile("aea936a39e444e30956165f496c19f16", destination, "private.bin", nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		t.Fatalf("就地写的成品放宽了组/其他用户权限: %o", mode)
	}
	if string(mustReadFile(t, destination)) != string(content) {
		t.Fatal("成品内容不符")
	}
}

// mustReadFile 读取测试产物并在失败时终止用例。
func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}
