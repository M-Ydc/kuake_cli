package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rangeLog 并发安全地记录取流请求的 Range 头。
type rangeLog struct {
	mu     sync.Mutex
	values []string
}

func (l *rangeLog) add(value string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.values = append(l.values, value)
}

func (l *rangeLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.values...)
}

// rangeBlobServer 模拟一个支持（或故意不支持）Range 的取流端点。
// failing 返回 true 的区间会得到 500，用于制造分片失败。
func rangeBlobServer(t *testing.T, content []byte, honorRange bool, failing func(start int64) bool) (*httptest.Server, *rangeLog) {
	t.Helper()
	log := &rangeLog{}
	size := len(content)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case FILE_DOWNLOAD:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0, "status": 200,
				"data": []map[string]interface{}{{"download_url": server.URL + "/blob", "size": size}},
			})
		case "/blob":
			requested := r.Header.Get("Range")
			log.add(requested)
			if !honorRange {
				// 服务端忽略 Range：返回 200 全量，客户端必须据此降级
				_, _ = w.Write(content)
				return
			}
			var start, end int64
			if _, err := fmt.Sscanf(requested, "bytes=%d-%d", &start, &end); err != nil {
				http.Error(w, "bad range", http.StatusBadRequest)
				return
			}
			if failing != nil && failing(start) {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(content[start : end+1])
		default:
			http.NotFound(w, r)
		}
	}))
	return server, log
}

func quarkClientFor(t *testing.T, server *httptest.Server) *QuarkClient {
	t.Helper()
	qc := NewQuarkClient("__pus=pusvalue=a; __puus=puusvalue=b")
	qc.SetBaseURL(server.URL)
	qc.authCheckValid = true
	qc.lastAuthCheck = time.Now()
	return qc
}

// stateDirFor 返回某次下载的状态目录（位图所在，仍在目标树之外）。
func stateDirFor(t *testing.T, fid, destination string) string {
	t.Helper()
	absolute, err := filepath.Abs(destination)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := stateDirectory(fid, absolute)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// seedInplacePrefixState 造出「我们自己上次没下完」的就地现场：
// 目标文件已顺序写入 prefix 字节，并留下匹配的前缀位图（PartSize==0）。
func seedInplacePrefixState(t *testing.T, fid, destination string, prefix []byte, total int64) {
	t.Helper()
	stateDir := stateDirFor(t, fid, destination)
	if err := os.WriteFile(destination, prefix, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateDownloadParts(stateDir, mustAbs(t, destination), fid, total, 0); err != nil {
		t.Fatal(err)
	}
}

// seedInplaceShardedState 造出分片模式的中断现场：目标文件已预分配成完整尺寸，
// 位图记录 base 之前的分片已完成。
func seedInplaceShardedState(t *testing.T, fid, destination string, total, partSize int64, completed ...int) string {
	t.Helper()
	absolute := mustAbs(t, destination)
	stateDir := stateDirFor(t, fid, destination)
	file, err := os.OpenFile(absolute, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(total); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := loadOrCreateDownloadParts(stateDir, absolute, fid, total, partSize)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("no state created")
	}
	for _, index := range completed {
		if err := state.markDone(index); err != nil {
			t.Fatal(err)
		}
	}
	return absolute
}

func mustAbs(t *testing.T, path string) string {
	t.Helper()
	absolute, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return absolute
}

// enableParallelDownloadForTest 下调分片阈值，使测试不必真的搬运 16 MiB 数据。
func enableParallelDownloadForTest(t *testing.T, parallel string) {
	t.Helper()
	restore := MinParallelDownloadSize
	MinParallelDownloadSize = 1 << 20
	t.Cleanup(func() { MinParallelDownloadSize = restore })
	t.Setenv("KUAKE_DOWNLOAD_PARALLEL", parallel)
	t.Setenv("KUAKE_DOWNLOAD_PART_MB", "1")
}

// assertCompletedMarker 校验状态已被压缩为「完成标记」：保留而不删除，
// 才能既支持安全幂等跳过，又不把稀疏空壳误当成品。
func assertCompletedMarker(t *testing.T, stateDir string) {
	t.Helper()
	payload, err := os.ReadFile(statePartsPath(stateDir))
	if err != nil {
		t.Fatalf("完成标记应保留（供幂等跳过）: %v", err)
	}
	var stored downloadParts
	if err := json.Unmarshal(payload, &stored); err != nil {
		t.Fatalf("完成标记损坏: %v", err)
	}
	if !stored.Complete {
		t.Fatalf("缺少完成标记: %s", payload)
	}
	if len(stored.Done) != 0 {
		t.Fatalf("完成标记应已压缩掉分片明细，实际仍有 %d 项", len(stored.Done))
	}
}

// 达到阈值的大文件必须被拆成多条 Range 连接，这是绕开单连接带宽墙的手段。
func TestDownloadFileUsesParallelParts(t *testing.T) {
	isolateDownloadCache(t)
	enableParallelDownloadForTest(t, "4")
	const fid = "aea936a39e444e30956165f496c19f16"

	content := make([]byte, 3<<20) // 3 MiB / 1 MiB 分片 → 3 片
	for i := range content {
		content[i] = byte(i % 251)
	}
	server, log := rangeBlobServer(t, content, true, nil)
	defer server.Close()

	qc := quarkClientFor(t, server)
	destination := filepath.Join(t.TempDir(), "big.bin")
	if err := qc.DownloadFile(fid, destination, "big.bin", nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("content mismatch: got %d bytes, want %d", len(got), len(content))
	}
	seen := map[string]bool{}
	for _, value := range log.all() {
		if !strings.HasPrefix(value, "bytes=") {
			t.Fatalf("分片请求缺少 Range 头: %q", value)
		}
		seen[value] = true
	}
	if len(seen) < 2 {
		t.Fatalf("只请求了 %d 个区间，分片并发未生效: %v", len(seen), seen)
	}
	// 数据就地写在目标路径，不再产生第二份成品
	if extra, _ := filepath.Glob(filepath.Join(filepath.Dir(destination), "*.part*")); len(extra) != 0 {
		t.Fatalf("就地写不应产生附带文件: %v", extra)
	}
	assertCompletedMarker(t, stateDirFor(t, fid, destination))
}

// 续传必须按位图跳过已完成分片，只拉取缺失的部分。
//
// content 的前 1 MiB 保持全零，正好等于已完成分片在预分配文件里的空洞内容，
// 因此「跳过片 0」既能从请求日志验证，又不会破坏最终校验。
func TestDownloadFileParallelSkipsCompletedParts(t *testing.T) {
	isolateDownloadCache(t)
	enableParallelDownloadForTest(t, "2")
	const fid = "aea936a39e444e30956165f496c19f16"

	content := make([]byte, 3<<20)
	for i := 1 << 20; i < len(content); i++ {
		content[i] = byte(i % 251)
	}
	server, log := rangeBlobServer(t, content, true, nil)
	defer server.Close()

	qc := quarkClientFor(t, server)
	destination := filepath.Join(t.TempDir(), "resume.bin")
	seedInplaceShardedState(t, fid, destination, 3<<20, 1<<20, 0)

	if err := qc.DownloadFile(fid, destination, "resume.bin", nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatal("续传后的内容不完整")
	}
	requested := log.all()
	if len(requested) != 2 {
		t.Fatalf("续传应只请求缺失的 2 个分片，实际 %v", requested)
	}
	for _, value := range requested {
		if value == "bytes=0-1048575" {
			t.Fatalf("已完成分片被重复下载: %v", requested)
		}
	}
}

// 位图还在、数据文件却被删了：进度必须作废，否则会交付满是空洞的成品。
func TestDownloadFileDiscardsProgressWhenDataMissing(t *testing.T) {
	isolateDownloadCache(t)
	enableParallelDownloadForTest(t, "2")
	const fid = "aea936a39e444e30956165f496c19f16"

	content := make([]byte, 3<<20)
	for i := range content {
		content[i] = byte(i % 199)
	}
	server, log := rangeBlobServer(t, content, true, nil)
	defer server.Close()

	qc := quarkClientFor(t, server)
	destination := filepath.Join(t.TempDir(), "dangling.bin")
	absolute := seedInplaceShardedState(t, fid, destination, 3<<20, 1<<20, 0, 1, 2)
	if err := os.Remove(absolute); err != nil {
		t.Fatal(err)
	}

	if err := qc.DownloadFile(fid, destination, "dangling.bin", nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatal("进度作废后必须完整重下并得到正确内容")
	}
	if len(log.all()) < 3 {
		t.Fatalf("数据已丢失却只请求了 %d 个分片", len(log.all()))
	}
}

// 服务端忽略 Range 时必须自动退回单连接，结果仍要正确。
func TestDownloadFileFallsBackWhenRangeIgnored(t *testing.T) {
	isolateDownloadCache(t)
	enableParallelDownloadForTest(t, "4")

	content := make([]byte, 2<<20)
	for i := range content {
		content[i] = byte(i % 197)
	}
	server, log := rangeBlobServer(t, content, false, nil)
	defer server.Close()

	qc := quarkClientFor(t, server)
	destination := filepath.Join(t.TempDir(), "fallback.bin")
	if err := qc.DownloadFile("aea936a39e444e30956165f496c19f16", destination, "fallback.bin", nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("降级下载内容不符: %d vs %d", len(got), len(content))
	}
	// 分片状态被降级时作废，改由单连接完成，最终仍应留下完成标记
	assertCompletedMarker(t, stateDirFor(t, "aea936a39e444e30956165f496c19f16", destination))
	if len(log.all()) < 2 {
		t.Fatal("expected a sharded attempt followed by the sequential fallback")
	}
}

// 远端体积变化后，旧位图不能再被采信，且我们自己的残留数据要被清空。
func TestDownloadPartsDiscardsStaleTotal(t *testing.T) {
	isolateDownloadCache(t)
	target := filepath.Join(t.TempDir(), "data.bin")
	absolute := mustAbs(t, target)
	stateDir := stateDirFor(t, "fid", target)

	state, err := loadOrCreateDownloadParts(stateDir, absolute, "fid", 3<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil || len(state.Done) != 3 {
		t.Fatalf("unexpected state: %#v", state)
	}
	if err := os.WriteFile(target, make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := state.markDone(0); err != nil {
		t.Fatal(err)
	}
	if stored, readErr := os.ReadFile(statePartsPath(stateDir)); readErr != nil {
		t.Fatalf("位图未持久化: %v", readErr)
	} else if !strings.Contains(string(stored), "\"done\":[true,") {
		t.Fatalf("位图内容异常: %s", string(stored))
	}

	reloaded, err := loadOrCreateDownloadParts(stateDir, absolute, "fid", 9<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded == nil {
		t.Fatal("expected a fresh state")
	}
	if len(reloaded.Done) != 9 || reloaded.Base != 0 {
		t.Fatalf("stale progress reused: parts=%d base=%d", len(reloaded.Done), reloaded.Base)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	// 元数据函数不得处置目标文件——那里可能不是本次下载的产物。
	// 安全性由「重建后的位图全部未完成」保证：每个区间都会被重新写入。
	if info.Size() != 1024 {
		t.Fatalf("loadOrCreate 不应改动目标文件，实际尺寸被改为 %d", info.Size())
	}
	for i, done := range reloaded.Done {
		if done {
			t.Fatalf("重建的位图应全部未完成，分片 %d 却已标记完成", i)
		}
	}
}

// memWriterAt 让分片测试不必落盘。
type memWriterAt struct{ data []byte }

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > int64(len(m.data)) {
		return 0, io.ErrShortWrite
	}
	copy(m.data[off:], p)
	return len(p), nil
}

// 瞬时 5xx 与限流必须退避重试；请求本身无效的状态码则应立刻失败。
func TestTransientServerErrorsAreRetryable(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout,
		http.StatusTooManyRequests, http.StatusRequestTimeout} {
		if !isRetryableDownloadError(&downloadHTTPError{status: status}) {
			t.Errorf("status %d 应可重试", status)
		}
	}
	for _, status := range []int{http.StatusNotFound, http.StatusBadRequest, http.StatusForbidden} {
		if isRetryableDownloadError(&downloadHTTPError{status: status}) {
			t.Errorf("status %d 不应重试", status)
		}
	}
	// 截断与长度不符都是「这次没拿全」，不是「这个文件拿不到」
	if !isRetryableDownloadError(&incompletePartError{got: 2, want: 4}) {
		t.Error("短读应可重试补齐")
	}
	if !isRetryableDownloadError(&rangeMismatchError{msg: "range mismatch"}) {
		t.Error("长度声明不符应可重试（常见于代理抖动）")
	}
}

// HTTP/2 GOAWAY 是连接轮换信号而非致命错误：跨文件复用连接池时，
// 服务端按累计流数收口连接（实测在 1999 流附近），必须重试而不是终止整场下载。
func TestGoAwayIsRetryableConnectionDrain(t *testing.T) {
	goAway := errors.New(`read body: http2: server sent GOAWAY and closed the connection; LastStreamID=1999, ErrCode=NO_ERROR, debug=""`)
	if !isRetryableDownloadError(goAway) {
		t.Fatal("GOAWAY 应判为可重试")
	}
	if !isConnectionDrainError(goAway) {
		t.Fatal("GOAWAY 应识别为连接轮换（可立即重试，无需退避）")
	}
	// 业务性错误不能被误判成连接轮换
	if isConnectionDrainError(errors.New("download failed: status 404")) {
		t.Fatal("404 不是连接轮换")
	}
}

// 服务端提前结束造成的短读必须重试补齐，且重试要覆盖同一区间、不产生脏数据。
func TestFetchPartRetriesAfterTruncatedPart(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := hits.Add(1)
		w.Header().Set("Content-Range", "bytes 0-3/4")
		w.WriteHeader(http.StatusPartialContent)
		if attempt == 1 {
			_, _ = w.Write([]byte("ab")) // 故意短读
			return
		}
		_, _ = w.Write([]byte("abcd"))
	}))
	defer server.Close()

	qc := NewQuarkClient("__pus=pusvalue=a; __puus=puusvalue=b")
	qc.authCheckValid = true
	qc.lastAuthCheck = time.Now()
	link := &downloadLink{URL: server.URL, UserAgent: quarkClientUA, Cookie: "__pus=pusvalue=1"}
	target := &memWriterAt{data: make([]byte, 4)}
	var downloaded atomic.Int64

	if err := qc.fetchPart(context.Background(), newLinkSource(qc, "fid", link), 0, 0, 3, target, &downloaded); err != nil {
		t.Fatalf("短读后应重试成功: %v", err)
	}
	if string(target.data) != "abcd" {
		t.Fatalf("data = %q, want abcd", target.data)
	}
	if hits.Load() < 2 {
		t.Fatalf("未发生重试，请求数 = %d", hits.Load())
	}
}

// 分片在首个 502 后必须重试并最终成功，而不是让整场大文件下载报废。
func TestFetchPartRetriesTransientServerError(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-3/4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("abcd"))
	}))
	defer server.Close()

	qc := NewQuarkClient("__pus=pusvalue=a; __puus=puusvalue=b")
	qc.authCheckValid = true
	qc.lastAuthCheck = time.Now()
	link := &downloadLink{URL: server.URL, UserAgent: quarkClientUA, Cookie: "__pus=pusvalue=1"}
	target := &memWriterAt{data: make([]byte, 4)}
	var downloaded atomic.Int64

	if err := qc.fetchPart(context.Background(), newLinkSource(qc, "fid", link), 0, 0, 3, target, &downloaded); err != nil {
		t.Fatalf("首个 502 后应重试成功: %v", err)
	}
	if string(target.data) != "abcd" {
		t.Fatalf("data = %q", target.data)
	}
	if hits.Load() < 2 {
		t.Fatalf("未发生重试，请求数 = %d", hits.Load())
	}
	if downloaded.Load() != 4 {
		t.Fatalf("downloaded = %d, want 4", downloaded.Load())
	}
}

// 进度必须单调不回退，且由单一 goroutine 上报，避免调用方在回调里竞争。
func TestDownloadFileParallelReportsProgress(t *testing.T) {
	isolateDownloadCache(t)
	enableParallelDownloadForTest(t, "4")

	content := make([]byte, 3<<20)
	server, _ := rangeBlobServer(t, content, true, nil)
	defer server.Close()

	qc := quarkClientFor(t, server)
	destination := filepath.Join(t.TempDir(), "progress.bin")
	var mu sync.Mutex
	var reports, outOfOrder int
	last := int64(-1)
	if err := qc.DownloadFile("aea936a39e444e30956165f496c19f16", destination, "progress.bin", func(p *DownloadProgress) {
		mu.Lock()
		defer mu.Unlock()
		reports++
		if p.Downloaded < last {
			outOfOrder++
		}
		last = p.Downloaded
	}); err != nil {
		t.Fatal(err)
	}
	if reports < 1 {
		t.Fatal("没有任何进度上报")
	}
	if last != int64(len(content)) {
		t.Fatalf("最后一次进度 = %d, want %d", last, len(content))
	}
	if outOfOrder != 0 {
		t.Fatalf("进度出现回退 %d 次", outOfOrder)
	}
}

// 就地写不经过复制，完整性校验必须拦住「服务端提前结束」的截断响应。
func TestDownloadFileReportsTruncatedStream(t *testing.T) {
	isolateDownloadCache(t)
	content := []byte("this transfer will be cut short")
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case FILE_DOWNLOAD:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0, "status": 200,
				"data": []map[string]interface{}{{"download_url": server.URL + "/blob", "size": len(content)}},
			})
		case "/blob":
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			_, _ = w.Write(content[:8])
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	qc := quarkClientFor(t, server)
	destination := filepath.Join(t.TempDir(), "truncated.bin")
	if err := qc.DownloadFile("aea936a39e444e30956165f496c19f16", destination, "truncated.bin", nil); err == nil {
		t.Fatal("截断的传输必须报错")
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > int64(len(content)) {
		t.Fatalf("成品比预期还大: %d", info.Size())
	}
	// 进度状态必须保留，供重试续传
	if _, err := os.Stat(statePartsPath(stateDirFor(t, "aea936a39e444e30956165f496c19f16", destination))); err != nil {
		t.Fatalf("截断后应保留续传状态: %v", err)
	}
}
