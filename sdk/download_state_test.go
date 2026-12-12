package sdk

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func isolateDownloadCache(t *testing.T) {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv("HOME", cache)
}

// 远端可以真的存在一个叫 "x.part" 的文件。就地写不再用「目标名 + .part」当断点，
// 因此这两个下载各写各的路径，互不冒充——这正是 v1.6.0 修掉的那类数据损坏。
func TestDownloadFilePreservesLegitimatePartNames(t *testing.T) {
	for _, order := range [][]string{{"a.bin.part", "a.bin"}, {"a.bin", "a.bin.part"}} {
		for _, concurrent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/concurrent=%v", order, concurrent), func(t *testing.T) {
				isolateDownloadCache(t)
				contents := map[string]string{"a.bin": "hello resumable world", "a.bin.part": "WRONG!"}
				var server *httptest.Server
				server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == FILE_DOWNLOAD {
						var request struct {
							FIDs []string `json:"fids"`
						}
						if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
							t.Error(err)
							return
						}
						name := "a.bin"
						if request.FIDs[0] == "part" {
							name = "a.bin.part"
						}
						_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "status": 200, "data": []map[string]string{{"download_url": server.URL + "/" + name}}})
						return
					}
					if r.Header.Get("Range") != "" {
						t.Errorf("unproven resume requested: %s", r.Header.Get("Range"))
					}
					_, _ = w.Write([]byte(contents[strings.TrimPrefix(r.URL.Path, "/")]))
				}))
				defer server.Close()
				qc := NewQuarkClient("__pus=test; __puus=test")
				qc.SetBaseURL(server.URL)
				qc.authCheckValid = true
				qc.lastAuthCheck = time.Now()
				dir := t.TempDir()
				var wg sync.WaitGroup
				for _, name := range order {
					run := func(name string) {
						defer wg.Done()
						fid := "main"
						if name == "a.bin.part" {
							fid = "part"
						}
						if err := qc.DownloadFile(fid, filepath.Join(dir, name), name, nil); err != nil {
							t.Error(err)
						}
					}
					wg.Add(1)
					if concurrent {
						go run(name)
					} else {
						run(name)
					}
				}
				wg.Wait()
				for name, want := range contents {
					got, err := os.ReadFile(filepath.Join(dir, name))
					if err != nil || string(got) != want {
						t.Errorf("%s = %q, %v; want %q", name, got, err, want)
					}
				}
			})
		}
	}
}

// 目标上已有同名文件时：体积一致就幂等跳过，不一致就改名保留，绝不覆盖。
// 截断的传输必须报错并留下可续传现场。
func TestDownloadFileBacksUpUnrelatedSameNameFile(t *testing.T) {
	isolateDownloadCache(t)
	content := "hello resumable world"
	const fid = "aea936a39e444e30956165f496c19f16"
	requests := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == FILE_DOWNLOAD {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "status": 200, "data": []map[string]string{{"download_url": server.URL + "/blob"}}})
			return
		}
		requests++
		if requests == 1 {
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			_, _ = w.Write([]byte(content[:6]))
			return
		}
		if got := r.Header.Get("Range"); got != "bytes=6-" {
			t.Errorf("Range=%q", got)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 6-%d/%d", len(content)-1, len(content)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(content[6:]))
	}))
	defer server.Close()

	qc := quarkClientFor(t, server)
	dir := t.TempDir()
	target := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(target, []byte("old target"), 0o600); err != nil {
		t.Fatal(err)
	}
	sibling := target + ".part"
	if err := os.WriteFile(sibling, []byte("legitimate sibling"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 首轮故意被截断：必须报错，不能把 6 字节的残件当成品
	if err := qc.DownloadFile(fid, target, "a.bin", nil); err == nil {
		t.Fatal("expected interrupted transfer to be reported")
	}
	backups, _ := filepath.Glob(filepath.Join(dir, "a.bin.kuake-backup-*"))
	if len(backups) != 1 {
		t.Fatalf("同名的外来文件应被改名保留且只有一个备份，实际 %v", backups)
	}
	if preserved, _ := os.ReadFile(backups[0]); string(preserved) != "old target" {
		t.Fatalf("备份内容被改动: %q", preserved)
	}
	if partial, _ := os.ReadFile(target); string(partial) != content[:6] {
		t.Fatalf("半成品现场异常: %q", partial)
	}
	if other, _ := os.ReadFile(sibling); string(other) != "legitimate sibling" {
		t.Fatalf("无关的 .part 文件被动过: %q", other)
	}

	// 次轮凭位图续传补完，并且不得再产生第二个备份
	if err := qc.DownloadFile(fid, target, "a.bin", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != content {
		t.Fatalf("content=%q", got)
	}
	if again, _ := filepath.Glob(filepath.Join(dir, "a.bin.kuake-backup-*")); len(again) != 1 {
		t.Fatalf("续传不应再次备份: %v", again)
	}
}

// 只有我们自己的完成标记才允许幂等跳过：先正常下完，再重跑同一命令。
func TestDownloadFileSkipsAfterCompletedMarker(t *testing.T) {
	isolateDownloadCache(t)
	const fid = "aea936a39e444e30956165f496c19f16"
	content := []byte("already complete payload")
	server, log := rangeBlobServer(t, content, false, nil)
	defer server.Close()

	qc := quarkClientFor(t, server)
	dir := t.TempDir()
	target := filepath.Join(dir, "done.bin")
	if err := qc.DownloadFile(fid, target, "done.bin", nil); err != nil {
		t.Fatal(err)
	}
	firstStreams := len(log.all())
	if firstStreams == 0 {
		t.Fatal("首轮应当真实取流")
	}
	before, _ := os.Stat(target)

	if err := qc.DownloadFile(fid, target, "done.bin", nil); err != nil {
		t.Fatal(err)
	}
	if extra := len(log.all()) - firstStreams; extra != 0 {
		t.Fatalf("已有完成标记却多取了 %d 次流", extra)
	}
	if backups, _ := filepath.Glob(filepath.Join(dir, "*.kuake-backup-*")); len(backups) != 0 {
		t.Fatalf("幂等跳过不应产生备份: %v", backups)
	}
	if after, _ := os.Stat(target); !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("文件被改写了")
	}
}

// 中断留下的稀疏空壳尺寸与成品完全一致，但没有完成标记：
// 绝不能当作「已下载」跳过，否则会把满是空洞的损坏文件交付出去。
func TestDownloadFileDoesNotTrustSparseShell(t *testing.T) {
	isolateDownloadCache(t)
	enableParallelDownloadForTest(t, "2")
	const fid = "aea936a39e444e30956165f496c19f16"

	content := make([]byte, 3<<20)
	for i := range content {
		content[i] = byte(i%251) + 1 // 全非零，空洞（0）可被区分
	}
	server, _ := rangeBlobServer(t, content, true, nil)
	defer server.Close()

	qc := quarkClientFor(t, server)
	dir := t.TempDir()
	destination := filepath.Join(dir, "shell.bin")
	shell, err := os.OpenFile(destination, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := shell.Truncate(3 << 20); err != nil {
		shell.Close()
		t.Fatal(err)
	}
	shell.Close()

	if err := qc.DownloadFile(fid, destination, "shell.bin", nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatal("稀疏空壳被当成了成品：下载结果损坏")
	}
	if backups, _ := filepath.Glob(filepath.Join(dir, "shell.bin.kuake-backup-*")); len(backups) != 1 {
		t.Fatalf("原空壳应被改名保留而非静默覆盖: %v", backups)
	}
}

// 状态目录按「远程文件 ID + 本地绝对路径」隔离；identity 不符时只清元数据，
// 绝不允许顺手删掉用户目标位置上的数据文件。
func TestStateDirectoryRequiresMatchingIdentity(t *testing.T) {
	isolateDownloadCache(t)
	target := filepath.Join(t.TempDir(), "file.bin")
	first, err := stateDirectory("first", target)
	if err != nil {
		t.Fatal(err)
	}
	other, err := stateDirectory("second", target)
	if err != nil {
		t.Fatal(err)
	}
	if first == other {
		t.Fatal("different remote IDs share state")
	}
	another, err := stateDirectory("first", target+".part")
	if err != nil {
		t.Fatal(err)
	}
	if first == another {
		t.Fatal("different target paths share state")
	}
	// 伪造 identity 后重新进入：元数据被丢弃，但状态目录仍可用
	if err := os.WriteFile(filepath.Join(first, "identity.json"), []byte(`{"version":2,"fid":"wrong","target":"wrong"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := stateDirectory("first", target)
	if err != nil {
		t.Fatal(err)
	}
	if reopened != first {
		t.Fatal("状态目录不稳定")
	}
	if _, err := os.Stat(statePartsPath(first)); !os.IsNotExist(err) {
		t.Fatal("不匹配的进度未被清除")
	}
}

// backupExistingFile 只做改名，不删除；目录等异常对象必须报错而不是硬来。
func TestBackupExistingFileKeepsContentAndNeverDeletes(t *testing.T) {
	dir := t.TempDir()
	if _, err := backupExistingFile(filepath.Join(dir, "missing")); err != nil {
		t.Fatalf("目标不存在应直接返回: %v", err)
	}
	target := filepath.Join(dir, "keep.bin")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	backup, err := backupExistingFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if backup == "" {
		t.Fatal("expected a backup path")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("原路径未被腾出")
	}
	if got, _ := os.ReadFile(backup); string(got) != "original" {
		t.Fatalf("备份内容不符: %q", got)
	}

	// 同一秒内再次备份不能覆盖上一个备份
	if err := os.WriteFile(target, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	backup2, err := backupExistingFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if backup2 == backup {
		t.Fatal("两个备份重名，会丢数据")
	}
	if got, _ := os.ReadFile(backup); string(got) != "original" {
		t.Fatalf("旧备份被覆盖: %q", got)
	}

	// 目标是目录时必须拒绝，而不是把目录改名或往里写
	directory := filepath.Join(dir, "folder")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := backupExistingFile(directory); err == nil {
		t.Fatal("目录目标应报错")
	}
	if _, err := os.Stat(directory); err != nil {
		t.Fatal("目录被破坏了")
	}
}

// 同一目标的并发下载必须被串行化，且完成后幂等跳过，不产生备份。
func TestConcurrentDownloadSameTarget(t *testing.T) {
	isolateDownloadCache(t)
	content := "same target concurrent content"
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == FILE_DOWNLOAD {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "status": 200, "data": []map[string]string{{"download_url": server.URL + "/blob"}}})
			return
		}
		_, _ = w.Write([]byte(content))
	}))
	defer server.Close()
	qc := quarkClientFor(t, server)
	target := filepath.Join(t.TempDir(), "target.bin")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := qc.DownloadFile("main", target, "target.bin", nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got, err := os.ReadFile(target)
	if err != nil || string(got) != content {
		t.Fatalf("target=%q %v", got, err)
	}
	if backups, _ := filepath.Glob(filepath.Join(filepath.Dir(target), "*.kuake-backup-*")); len(backups) != 0 {
		t.Fatalf("并发同目标不应产生备份: %v", backups)
	}
	downloadLocks.Lock()
	defer downloadLocks.Unlock()
	if len(downloadLocks.entries) != 0 {
		t.Fatalf("lock entries leaked: %d", len(downloadLocks.entries))
	}
}

// 完成判定必须基于我们自己的标记，而不是文件尺寸。
func TestInspectDownloadStateRequiresCompleteMarker(t *testing.T) {
	isolateDownloadCache(t)
	target := filepath.Join(t.TempDir(), "x.bin")
	absolute := mustAbs(t, target)
	stateDir := stateDirFor(t, "fid", target)

	// 尺寸与远端完全相符，但没有我们的任何状态 → 不可信
	if err := os.WriteFile(target, make([]byte, 4<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	summary, err := inspectDownloadState(stateDir, "fid", absolute, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Complete {
		t.Fatal("仅凭尺寸相符不得判定为已完成")
	}
	if summary.Ours {
		t.Fatal("没有位图时目标不属于本次下载")
	}

	// 写入完成标记后才认定完成
	state, err := loadOrCreateDownloadParts(stateDir, absolute, "fid", 4<<20, 1<<20)
	if err != nil || state == nil {
		t.Fatalf("state: %v %#v", err, state)
	}
	if err := state.markComplete(); err != nil {
		t.Fatal(err)
	}
	if again, err := inspectDownloadState(stateDir, "fid", absolute, 4<<20); err != nil || !again.Complete {
		t.Fatalf("完成标记应被识别: complete=%v err=%v", again.Complete, err)
	}

	// 成品被删除后标记失效，且不得被当成「我们的未完成产物」
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if stale, err := inspectDownloadState(stateDir, "fid", absolute, 4<<20); err != nil || stale.Complete {
		t.Fatalf("成品已删除，标记应失效: %+v err=%v", stale, err)
	}
}

// 状态目录被外部清理后（就地写之后那里只剩几十 KB，极易被当作垃圾删除），
// 进度写入必须自愈重建，而不是让整场下载以错误终止。
func TestDownloadPartsFlushRecreatesRemovedStateDir(t *testing.T) {
	isolateDownloadCache(t)
	target := filepath.Join(t.TempDir(), "state.bin")
	stateDir := stateDirFor(t, "fid", target)
	state, err := loadOrCreateDownloadParts(stateDir, mustAbs(t, target), "fid", 3<<20, 1<<20)
	if err != nil || state == nil {
		t.Fatalf("state: %v %#v", err, state)
	}
	if err := os.RemoveAll(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := state.markDone(1); err != nil {
		t.Fatalf("状态目录被删后应自愈: %v", err)
	}
	if _, err := os.Stat(statePartsPath(stateDir)); err != nil {
		t.Fatalf("位图未重建: %v", err)
	}
}
