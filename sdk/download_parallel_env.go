package sdk

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// 单文件分片并发下载的参数。
//
// 背景：夸克对**单条连接**有带宽墙，SVIP 也一样，只能靠多条 Range 连接叠加吞吐。
// 重构前本仓库只有目录级的文件并发（--workers），单个大文件始终是一条连接，
// 这正是「下载大文件很慢」的直接原因。上传侧早已有 KUAKE_UPLOAD_PARALLEL，
// 这里按同一套约定为下载补齐。
const (
	// DownloadParallelEnvMax 与 cmd 侧的 --parts 上限保持一致。
	DownloadParallelEnvMax = 64
	// defaultDownloadParallel 未配置时的并发连接数。社区实测 8 条仍偏慢、
	// 上百条受限于本地磁盘与出口带宽，16 是收益/风险的折中值。
	defaultDownloadParallel = 16
	// DefaultDownloadPartSize 分片大小（8 MiB）：足够摊薄握手开销，又便于中断续传。
	DefaultDownloadPartSize int64 = 8 << 20
	// maxPartDownloadTimeout 单片允许的最长耗时，防止半开连接把整个下载挂死。
	maxPartDownloadTimeout = 10 * time.Minute
)

// MinParallelDownloadSize 低于此体积不分片：握手与调度开销抵不过收益，
// 同时保证小文件的行为与重构前完全一致。声明为变量以便测试覆盖该边界。
var MinParallelDownloadSize int64 = 16 << 20

// downloadParallelFromEnv 解析 KUAKE_DOWNLOAD_PARALLEL（十进制整数，1–DownloadParallelEnvMax）。
// 未设置或非法时返回 (0, false)，由调用方决定默认值或不分片。
func downloadParallelFromEnv() (int, bool) {
	s := strings.TrimSpace(os.Getenv("KUAKE_DOWNLOAD_PARALLEL"))
	if s == "" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 1 || v > DownloadParallelEnvMax {
		return 0, false
	}
	return v, true
}

// downloadParallel 返回生效的分片并发数（含默认值）。
func downloadParallel() int {
	if n, ok := downloadParallelFromEnv(); ok {
		return n
	}
	return defaultDownloadParallel
}

// downloadPartSizeFromEnv 解析 KUAKE_DOWNLOAD_PART_MB（1–512 MiB）。
func downloadPartSizeFromEnv() (int64, bool) {
	s := strings.TrimSpace(os.Getenv("KUAKE_DOWNLOAD_PART_MB"))
	if s == "" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 1 || v > 512 {
		return 0, false
	}
	return int64(v) << 20, true
}

// downloadPartSize 返回生效的分片字节数（含默认值）。
func downloadPartSize() int64 {
	if n, ok := downloadPartSizeFromEnv(); ok {
		return n
	}
	return DefaultDownloadPartSize
}
