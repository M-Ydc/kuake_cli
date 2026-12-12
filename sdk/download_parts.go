package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// errRangeNotSupported 表示服务端忽略了 Range 请求（返回 200 全量而非 206）。
// 此时分片下载不可行，调用方必须退回单连接顺序传输。
var errRangeNotSupported = errors.New("download endpoint ignored Range")

// partsStateFileName 是分片位图的文件名，与 data.part 位于同一个隔离缓存目录内。
const partsStateFileName = "parts.json"

// webStreamUserAgent 是取流时使用的浏览器身份（直链以网页档签发时）。
const webStreamUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"

// downloadChunkBuffer 是单次读缓冲。高带宽下原来的 32 KiB 会成为吞吐天花板。
const downloadChunkBuffer = 512 << 10

// streamStallTimeout 是单连接传输的进度看门狗阈值：连续这么多字节没有任何进展即判定卡死。
// 取代原来的 http.Client.Timeout=2h —— 固定整体超时对大文件必然误杀，
// 而完全去掉又会让半开连接永久挂住，因此改为「有进展就续命」的空窗检测。
const streamStallTimeout = 60 * time.Second

// errDownloadAlreadyComplete 由位图里的完成标记触发：本工具已证明把该文件完整写到过这里。
// 用它而不是「目标文件大小恰好等于远端大小」来判定幂等——预分配的稀疏空壳
// 表观尺寸也是完整的，靠尺寸会把中断现场误判为已下载完成。
var errDownloadAlreadyComplete = errors.New("download already complete")

// downloadParts 记录单文件分片下载的进度。
//
// 分片模式与旧的「前缀续传」语义不同：partial 文件会被预分配成完整体积，
// 文件长度不再代表进度，进度只由 Base + 位图决定。因此只要位图存在，
// 后续重试就必须继续走分片模式，否则会把全尺寸空壳误判为已下载完成。
type downloadParts struct {
	path     string
	mu       sync.Mutex
	Version  int    `json:"version"`
	FID      string `json:"fid"`
	Target   string `json:"target"`
	Total    int64  `json:"total"`
	PartSize int64  `json:"part_size"`
	Base     int64  `json:"base"` // 位图之前的连续前缀长度（来自单连接模式的中断）
	Done     []bool `json:"done"` // 完成后压缩为 nil，配合 Complete 成为「完成标记」
	Complete bool   `json:"complete,omitempty"`

	warnedPersist atomic.Bool `json:"-"`
}

// warnOnce 只在第一次进度持久化失败时提示，避免每个分片刷一行。
func (p *downloadParts) warnOnce(err error) {
	if p.warnedPersist.Swap(true) {
		return
	}
	fmt.Fprintf(os.Stderr, "警告: 下载进度无法写入 %s（%v）；本次传输继续，但中断后可能无法续传\n", p.path, err)
}

// loadOrCreateDownloadParts 载入或新建进度位图。
//
// 位图是进度的唯一真相。数据就地写在 target，其文件长度有两种含义：
//   - 分片模式（PartSize>0）：文件被预分配成完整体积，长度不代表进度，只能采信位图；
//   - 前缀模式（PartSize==0）：单连接顺序写入，长度就是可信的连续前缀。
//
// 本函数只读写元数据，**绝不触碰目标文件**——那里可能是用户自己的数据。
// 腾位、清空等动作一律由调用方在确认归属后执行。
func loadOrCreateDownloadParts(stateDir, absoluteTarget, fid string, total, partSize int64) (*downloadParts, error) {
	path := statePartsPath(stateDir)

	if stored, err := os.ReadFile(path); err == nil {
		var existing downloadParts
		usable := json.Unmarshal(stored, &existing) == nil &&
			existing.Version == 2 && existing.FID == fid && existing.Target == absoluteTarget &&
			existing.Total == total && existing.PartSize == partSize && !existing.Complete
		if usable {
			if info, statErr := os.Stat(absoluteTarget); statErr == nil && info.Mode().IsRegular() {
				existing.path = path
				if existing.PartSize == 0 {
					// 前缀模式：只有我们自己顺序写过，文件长度即可信连续前缀
					size := info.Size()
					if total > 0 && size > total {
						size = total
					}
					existing.Base = size
				}
				return &existing, nil
			}
			// 数据文件已不在（用户删了或被清理）：进度必须作废，
			// 否则重建时会被当作「已完成分片」而交付一个满是空洞的文件。
		}
		// 元数据不再适用，清除；新建的位图 Done 全为 false，
		// 因此所有区间都会被重新写入，目标里的旧数据不会残留成假进度。
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	if partSize < 0 {
		return nil, fmt.Errorf("invalid part size")
	}
	state := &downloadParts{
		path:     path,
		Version:  2,
		FID:      fid,
		Target:   absoluteTarget,
		Total:    total,
		PartSize: partSize,
		Base:     0,
	}
	if partSize > 0 {
		count := int((total + partSize - 1) / partSize)
		if count < 1 {
			return nil, nil
		}
		state.Done = make([]bool, count)
	}
	if err := state.flush(); err != nil {
		return nil, err
	}
	return state, nil
}

// flush 原子写入位图（临时文件 + rename）。
//
// 状态目录可能被用户随手清理（就地写之后那里只剩几十 KB 元数据，很容易被当作垃圾删），
// 所以每次写入前重建目录；仍然失败也不该升级成致命错误——进度持久化只是加速手段，
// 丢了的后果是「下次重下」，而不是「这次白下」。
func (p *downloadParts) flush() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	payload, err := json.Marshal(p)
	if err != nil {
		return err
	}
	directory := filepath.Dir(p.path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".parts-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(payload); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, p.path)
}

// pending 返回尚未完成的分片下标。
func (p *downloadParts) pending() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]int, 0, len(p.Done))
	for i, done := range p.Done {
		if !done {
			out = append(out, i)
		}
	}
	return out
}

// bounds 返回指定分片的闭区间 [start, end]。
func (p *downloadParts) bounds(index int) (int64, int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	start := p.Base + int64(index)*p.PartSize
	end := start + p.PartSize - 1
	if end > p.Total-1 {
		end = p.Total - 1
	}
	return start, end
}

// markDone 标记分片完成并持久化，供中断后续传。
func (p *downloadParts) markDone(index int) error {
	p.mu.Lock()
	if index < 0 || index >= len(p.Done) {
		p.mu.Unlock()
		return fmt.Errorf("part index %d out of range", index)
	}
	p.Done[index] = true
	p.mu.Unlock()
	return p.flush()
}

// completedBytes 返回已落盘字节数（连续前缀 + 已完成分片）。
func (p *downloadParts) completedBytes() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	completed := p.Base
	for i, done := range p.Done {
		if !done {
			continue
		}
		start := p.Base + int64(i)*p.PartSize
		end := start + p.PartSize
		if end > p.Total {
			end = p.Total
		}
		completed += end - start
	}
	return completed
}

// markComplete 把进度压缩成「完成标记」：保留身份与体积，丢弃分片明细。
//
// 之后重跑同一命令可据此安全地幂等跳过。反过来，**没有这个标记时，目标文件哪怕
// 尺寸与远端一致也不能认定为已完成**——分片模式预分配出的稀疏空壳尺寸也是全的，
// 靠尺寸判断会把中断现场当成品交付（实测踩过：表观 40.5 GB、实际只有 15 GB）。
func (p *downloadParts) markComplete() error {
	p.mu.Lock()
	p.Complete = true
	p.Done = nil
	p.Base = p.Total
	p.mu.Unlock()
	return p.flush()
}

// discard 删除位图文件（进度作废、需要从头开始时）。
func (p *downloadParts) discard() {
	_ = os.Remove(p.path)
}

// linkSource 在多个分片 worker 之间共享并安全轮换下载直链。
//
// 长下载可能超过直链或 __puus 的有效期。worker 遇到 403 时不应各自疯狂重试，
// 而是统一在此换一条新直链，并做节流，避免一次网络抖动引发签发风暴。
type linkSource struct {
	qc          *QuarkClient
	fid         string
	mu          sync.Mutex
	current     *downloadLink
	refreshedAt time.Time
}

// newLinkSource 以初始直链创建共享直链源。
func newLinkSource(qc *QuarkClient, fid string, initial *downloadLink) *linkSource {
	return &linkSource{qc: qc, fid: fid, current: initial, refreshedAt: time.Now()}
}

func (l *linkSource) get() *downloadLink {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.current
}

// renew 换取新直链；距上次成功刷新不足 3 秒时复用现有链接。
func (l *linkSource) renew(ctx context.Context) (*downloadLink, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current != nil && time.Since(l.refreshedAt) < 3*time.Second {
		return l.current, nil
	}
	// 取流被拒（403）最常见的原因是 __puus 到期，所以这里无条件刷新票据，
	// 而不是等 ensureFreshPuus 的 100 分钟阈值；刷新失败不阻断换链尝试。
	if err := l.qc.refreshPuus(); err != nil && l.qc.Debug {
		fmt.Fprintf(os.Stderr, "[调试] 换直链前刷新 __puus 失败: %v\n", err)
	}
	link, err := l.qc.getDownloadLink(l.fid)
	if err != nil {
		return nil, err
	}
	l.current = link
	l.refreshedAt = time.Now()
	return link, nil
}

// downloadPartTransport 是分片下载专用连接池。
// 每条分片都是独立的长连接，必须放开空闲连接上限，否则并发会退化成排队。
var downloadPartTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 60 * time.Second}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          DownloadParallelEnvMax * 2,
	MaxIdleConnsPerHost:   DownloadParallelEnvMax,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   20 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
	WriteBufferSize:       64 << 10,
	ReadBufferSize:        512 << 10,
}

// streamClient 返回取流专用客户端：不设整体 Timeout（大文件必然超过任何固定值），
// 生命周期交给 context，并复用分片连接池。
func (qc *QuarkClient) streamClient() *http.Client {
	return &http.Client{Transport: downloadPartTransport}
}

// setStreamHeaders 为取流请求设置与直链签发时一致的身份头。
func (qc *QuarkClient) setStreamHeaders(req *http.Request, link *downloadLink) {
	agent := link.UserAgent
	if agent == "" {
		agent = webStreamUserAgent
	}
	req.Header.Set("User-Agent", agent)
	req.Header.Set("Referer", PAN_DOMAIN+"/")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Priority", "u=0, i")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	cookie := link.Cookie
	if cookie == "" {
		cookie = qc.cookieHeader()
	}
	req.Header.Set("Cookie", cookie)
}

// downloadHTTPError 是取流端返回的非预期状态码。
// 保留状态码才能区分「瞬时故障可重试」与「请求本身无效」。
type downloadHTTPError struct{ status int }

func (e *downloadHTTPError) Error() string {
	return fmt.Sprintf("download failed: status %d", e.status)
}

// Retryable 判断该状态码是否值得退避重试。
// 一场几十分钟的大文件下载里，网关抖动几乎必然出现，一次 5xx 就整体报废是不可接受的。
func (e *downloadHTTPError) Retryable() bool {
	switch e.status {
	case http.StatusRequestTimeout,
		http.StatusLocked,
		http.StatusFailedDependency,
		http.StatusTooEarly,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// downloadAuthError 表示取流被拒（直链签名或会话票据过期）。
type downloadAuthError struct{ status int }

func (e *downloadAuthError) Error() string {
	return fmt.Sprintf("download rejected: status %d", e.status)
}

// isAuthRejection 判断错误是否为取流鉴权失败（应换直链，而非盲目重试）。
func isAuthRejection(err error) bool {
	var target *downloadAuthError
	if errors.As(err, &target) {
		return true
	}
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusForbidden
}

// rangeMismatchError 表示响应声明的长度或区间起点与请求不符。
// 这通常来自中间代理抖动、或 CDN 回了错误的副本，重试是有意义的；
// 若持续不一致，重试次数用尽后依旧会以失败收场，不会静默交付坏数据。
type rangeMismatchError struct{ msg string }

func (e *rangeMismatchError) Error() string { return e.msg }

// incompletePartError 表示服务端提前结束、实际字节数不足。
// 它本身就是「传输不完整」的信号，重试通常即可补齐，必须与写盘失败等致命错误区分开，
// 否则一个偶发断流会让整场大文件下载白白报废。
type incompletePartError struct{ got, want int64 }

func (e *incompletePartError) Error() string {
	return fmt.Sprintf("incomplete part: got %d of %d bytes", e.got, e.want)
}

// isConnectionDrainError 识别「连接层被服务端收口」这类信号：HTTP/2 GOAWAY、
// 对端关闭、客户端连接丢失。它们的共同点是请求本身没问题，只是承载它的连接到期了；
// Transport 收到 GOAWAY 后会自动另起连接，因此应当立即重试，而不是退避空等。
func isConnectionDrainError(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	for _, pattern := range []string{"GOAWAY", "server closed", "http2: client connection lost"} {
		if strings.Contains(message, pattern) {
			return true
		}
	}
	return false
}

// maxPartAttempts 单个分片的尝试次数。跨文件复用连接池时长下载会连续命中多次
// GOAWAY，多给两次余量比让整场下载报废划算。
const maxPartAttempts = 5

// isRetryableDownloadError 复用上传侧对瞬时网络故障的判断，并补上连接层错误。
func isRetryableDownloadError(err error) bool {
	if err == nil || errors.Is(err, errRangeNotSupported) {
		return false
	}
	var httpErr *downloadHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Retryable()
	}
	var incomplete *incompletePartError
	if errors.As(err, &incomplete) {
		return true
	}
	var mismatch *rangeMismatchError
	if errors.As(err, &mismatch) {
		return true
	}
	if isConnectionDrainError(err) {
		return true
	}
	if isRetryableError(err) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// fetchRange 拉取闭区间 [start, end] 并随机写入 writeAt。
// 服务端返回 200 全量时报告 errRangeNotSupported，由上层降级为单连接。
func (qc *QuarkClient) fetchRange(ctx context.Context, link *downloadLink, start, end int64, writeAt io.WriterAt, onBytes func(int)) error {
	// 给单次尝试设时间上限，防止半开连接把整场下载挂死；失败后仍可重试。
	attemptCtx, cancel := context.WithTimeout(ctx, maxPartDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, link.URL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	qc.setStreamHeaders(req, link)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	resp, err := qc.streamClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK:
		return errRangeNotSupported
	case http.StatusForbidden:
		return &downloadAuthError{status: resp.StatusCode}
	default:
		return &downloadHTTPError{status: resp.StatusCode}
	}

	want := end - start + 1
	if resp.ContentLength >= 0 && resp.ContentLength != want {
		return &rangeMismatchError{msg: fmt.Sprintf("range mismatch: expected %d bytes, server declared %d", want, resp.ContentLength)}
	}
	if got, ok := contentRangeStart(resp.Header.Get("Content-Range")); ok && got != start {
		return &rangeMismatchError{msg: fmt.Sprintf("range mismatch: expected start %d, server returned %d", start, got)}
	}

	buf := make([]byte, downloadChunkBuffer)
	offset := start
	for {
		nr, readErr := resp.Body.Read(buf)
		if nr > 0 {
			if _, err := writeAt.WriteAt(buf[:nr], offset); err != nil {
				return fmt.Errorf("write file: %w", err)
			}
			offset += int64(nr)
			if onBytes != nil {
				onBytes(nr)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("read body: %w", readErr)
		}
	}
	if offset != end+1 {
		// 短读：远端提前结束。必须判失败，否则残缺文件会被标记为完成。
		return &incompletePartError{got: offset - start, want: want}
	}
	return nil
}

// contentRangeStart 解析 "bytes 6-20/21" 中的起始偏移。
func contentRangeStart(value string) (int64, bool) {
	if value == "" {
		return 0, false
	}
	start, err := parseContentRangeStart(value)
	if err != nil {
		return 0, false
	}
	return start, true
}

// transferWithParts 以共享直链源驱动分片并发下载，数据就地写入 absoluteTarget。
func (qc *QuarkClient) transferWithParts(link *downloadLink, fid, absoluteTarget string, state *downloadParts, progressCallback func(*DownloadProgress)) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// 一个文件传完就回收空闲连接：HTTP/2 是长连接多路复用，服务端按「累计流数」
	// 发 GOAWAY（实测在 1999 流附近）。不清理的话，同一次目录下载里后续文件
	// 会继承这批即将到期的连接，在传输中途被反复掐断。
	// CloseIdleConnections 只收空闲连接，不会打断其它 worker 正在跑的请求。
	defer downloadPartTransport.CloseIdleConnections()
	source := newLinkSource(qc, fid, link)
	return qc.downloadFileParallel(ctx, source, absoluteTarget, state, progressCallback)
}

// downloadFileParallel 用多条 Range 连接并发拉取剩余分片，数据就地写入 absoluteTarget。
// 返回 errRangeNotSupported 时调用方应退回单连接顺序传输。
func (qc *QuarkClient) downloadFileParallel(ctx context.Context, source *linkSource, absoluteTarget string, state *downloadParts, progressCallback func(*DownloadProgress)) error {
	// 首次下载时目标文件还不存在（外来同名文件已由上层改名备份），必须带 O_CREATE。
	file, err := os.OpenFile(absoluteTarget, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("open destination file: %w", err)
	}
	defer func() { _ = file.Close() }()

	// 预分配到完整体积，使各分片可以乱序 WriteAt；未写入的是空洞，不占磁盘块。
	if info, statErr := file.Stat(); statErr == nil && info.Size() != state.Total {
		if err := file.Truncate(state.Total); err != nil {
			return fmt.Errorf("preallocate destination file: %w", err)
		}
	}

	pending := state.pending()
	if len(pending) == 0 {
		return nil
	}
	concurrency := downloadParallel()
	if concurrency > len(pending) {
		concurrency = len(pending)
	}

	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var downloaded atomic.Int64
	downloaded.Store(state.completedBytes())

	var failMu sync.Mutex
	var firstErr error
	fail := func(err error) {
		failMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		failMu.Unlock()
		cancel()
	}

	var unsupported atomic.Bool
	jobs := make(chan int)
	var workers sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				if workCtx.Err() != nil {
					return
				}
				start, end := state.bounds(index)
				err := qc.fetchPart(workCtx, source, index, start, end, file, &downloaded)
				switch {
				case err == nil:
				case errors.Is(err, errRangeNotSupported):
					unsupported.Store(true)
					cancel()
					return
				case workCtx.Err() != nil:
					return
				default:
					fail(fmt.Errorf("part %d failed: %w", index, err))
					return
				}
				if workCtx.Err() != nil {
					return
				}
				if err := state.markDone(index); err != nil {
					// 进度写不进去不影响已落盘的数据，最坏是下次重下，不该终止整场传输
					state.warnOnce(err)
				}
			}
		}()
	}

	// 进度上报独立成 goroutine，避免多个 worker 并发回调造成调用方数据竞争。
	if progressCallback != nil {
		stop := make(chan struct{})
		var reporter sync.WaitGroup
		reporter.Add(1)
		go func() {
			defer reporter.Done()
			ticker := time.NewTicker(200 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					progressCallback(&DownloadProgress{Downloaded: downloaded.Load(), Total: state.Total})
				case <-stop:
					return
				}
			}
		}()
		defer func() {
			close(stop)
			reporter.Wait()
		}()
	}

feeder:
	for _, index := range pending {
		select {
		case jobs <- index:
		case <-workCtx.Done():
			break feeder
		}
	}
	close(jobs)
	workers.Wait()

	if unsupported.Load() {
		return errRangeNotSupported
	}
	failMu.Lock()
	err = firstErr
	failMu.Unlock()
	if err != nil {
		return err
	}
	if left := state.pending(); len(left) > 0 {
		return fmt.Errorf("%d download parts unfinished", len(left))
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync partial file: %w", err)
	}
	if progressCallback != nil {
		progressCallback(&DownloadProgress{Downloaded: state.Total, Total: state.Total})
	}
	return nil
}

// fetchPart 拉取单个分片，包含瞬时故障退避重试与鉴权失败换链。
func (qc *QuarkClient) fetchPart(ctx context.Context, source *linkSource, index int, start, end int64, writeAt io.WriterAt, downloaded *atomic.Int64) error {
	count := func(n int) { downloaded.Add(int64(n)) }
	attempts := 0
	for {
		link := source.get()
		if link == nil {
			fresh, err := source.renew(ctx)
			if err != nil {
				return err
			}
			link = fresh
		}
		err := qc.fetchRange(ctx, link, start, end, writeAt, count)
		if err == nil {
			return nil
		}
		if errors.Is(err, errRangeNotSupported) || ctx.Err() != nil {
			return err
		}
		if isAuthRejection(err) {
			// 直链签名或票据过期：换一条链重试，不消耗退避次数。
			if fresh, renewErr := source.renew(ctx); renewErr == nil {
				if retryErr := qc.fetchRange(ctx, fresh, start, end, writeAt, count); retryErr != nil {
					if !isAuthRejection(retryErr) {
						return retryErr
					}
				} else {
					return nil
				}
			}
		}
		if !isRetryableDownloadError(err) {
			return err
		}
		attempts++
		if attempts >= maxPartAttempts {
			return err
		}
		// 连接轮换（GOAWAY 等）：Transport 已备好新连接，立即重试，不必退避空等
		if isConnectionDrainError(err) {
			continue
		}
		backoff := time.Duration(1<<attempts) * time.Second
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
		timer.Stop()
	}
}
