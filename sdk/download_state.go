package sdk

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Serialize writes to the same destination while allowing directory workers to
// download different files concurrently. Entries live only while in use.
var downloadLocks = struct {
	sync.Mutex
	entries map[string]*downloadLock
}{entries: make(map[string]*downloadLock)}

type downloadLock struct {
	mu    sync.Mutex
	users int
}

func lockDownload(target string) func() {
	downloadLocks.Lock()
	entry := downloadLocks.entries[target]
	if entry == nil {
		entry = &downloadLock{}
		downloadLocks.entries[target] = entry
	}
	entry.users++
	downloadLocks.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		downloadLocks.Lock()
		entry.users--
		if entry.users == 0 {
			delete(downloadLocks.entries, target)
		}
		downloadLocks.Unlock()
	}
}

type downloadIdentity struct {
	Version int    `json:"version"`
	FID     string `json:"fid"`
	Target  string `json:"target"`
}

// stateDirectory 返回并创建该下载的状态目录。
//
// 目录里只放元数据（identity.json 与 parts.json）；**数据字节就地写入最终目标路径**，
// 不再产生 data.part。这样既省掉交付时那一次全量复制（以及成倍的磁盘峰值），
// 又保留了关键隔离性：进度状态仍然位于目标树之外，远端真实存在的 `x.part`
// 之类文件名不可能冒充本地断点（v1.6.0 修过的数据损坏问题）。
//
// 状态按「远程文件 ID + 本地绝对路径」哈希隔离。identity 不匹配时只清除元数据，
// 绝不删除目标文件——那可能是用户自己的数据，删除权在他手里，不在下载器手里。
func stateDirectory(fid, target string) (string, error) {
	target, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	identity := downloadIdentity{Version: 2, FID: fid, Target: target}
	payload, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolve download cache: %w", err)
	}
	key := fmt.Sprintf("%x", sha256.Sum256(payload))
	directory := filepath.Join(cache, "kuake", "downloads", key)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	metadata := filepath.Join(directory, "identity.json")
	parts := filepath.Join(directory, partsStateFileName)
	stored, readErr := os.ReadFile(metadata)
	var previous downloadIdentity
	if readErr == nil && json.Unmarshal(stored, &previous) == nil && previous == identity {
		return directory, nil
	}
	if readErr != nil && !os.IsNotExist(readErr) {
		return "", readErr
	}
	// 目录已存在但 identity 缺失/不符：丢弃残留进度，绝不接管。
	if err := os.Remove(parts); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.WriteFile(metadata, payload, 0o600); err != nil {
		return "", err
	}
	return directory, nil
}

// statePartsPath 返回状态目录内的位图路径。
func statePartsPath(stateDir string) string {
	return filepath.Join(stateDir, partsStateFileName)
}

// completedInProcess 记录本进程已经就地写完成的下载目标及其大小。
//
// 当远端没有声明体积时，无法靠「文件大小 == 预期大小」判断幂等；而同一进程里
// 刚刚交付的文件显然不该被自己的后续调用当作外来同名文件反复备份。目录下载的
// 重试、以及 --workers 下的并发同目标都依赖这条记录。
var completedInProcess = struct {
	sync.Mutex
	sizes map[string]int64
}{sizes: make(map[string]int64)}

func markDownloadCompleted(target string, size int64) {
	completedInProcess.Lock()
	defer completedInProcess.Unlock()
	completedInProcess.sizes[target] = size
}

// completedDownloadSize 返回本进程此前交付的同一目标大小。
func completedDownloadSize(target string) (int64, bool) {
	completedInProcess.Lock()
	defer completedInProcess.Unlock()
	size, ok := completedInProcess.sizes[target]
	return size, ok
}

// downloadStateSummary 是状态元数据对「目标文件归属」给出的结论。
type downloadStateSummary struct {
	// Complete：存在完成标记，且目标文件仍是那份被证明写完的成品 → 可幂等跳过。
	Complete bool
	// Ours：存在与本 fid+target 匹配的未完成进度 → 目标文件是我们自己写的产物。
	Ours bool
}

// inspectDownloadState 判定目标位置上的文件与本次下载的关系。
//
// 只认元数据，绝不用「尺寸恰好相等」当证据：分片模式预分配出的稀疏空壳，
// 表观尺寸和成品一样，靠尺寸判完成会把损坏文件当作已下载交付出去。
func inspectDownloadState(stateDir, fid, absoluteTarget string, total int64) (downloadStateSummary, error) {
	var summary downloadStateSummary
	payload, err := os.ReadFile(statePartsPath(stateDir))
	if err != nil {
		if os.IsNotExist(err) {
			return summary, nil
		}
		return summary, err
	}
	var stored downloadParts
	if json.Unmarshal(payload, &stored) != nil {
		return summary, nil
	}
	if stored.Version != 2 || stored.FID != fid || stored.Target != absoluteTarget {
		return summary, nil
	}
	summary.Ours = !stored.Complete
	if stored.Complete && (total <= 0 || stored.Total == total) {
		if info, statErr := os.Stat(absoluteTarget); statErr == nil && info.Mode().IsRegular() &&
			(total <= 0 || info.Size() == total) {
			summary.Complete = true
		}
	}
	return summary, nil
}

// backupExistingFile 把目标位置上已存在的同名文件改名保留，为就地下载腾位。
//
// 只做改名，绝不做删除：网盘里同名的本地文件可能是用户自己的数据。
// 返回备份后的路径；目标不存在时返回 ("", nil)。
func backupExistingFile(target string) (string, error) {
	info, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("destination %q exists and is not a regular file", filepath.Base(target))
	}
	base := fmt.Sprintf("%s.kuake-backup-%s", target, time.Now().Format("20060102-150405"))
	candidate := base
	for i := 1; ; i++ {
		if _, statErr := os.Lstat(candidate); os.IsNotExist(statErr) {
			break
		}
		candidate = fmt.Sprintf("%s-%d", base, i)
	}
	if err := os.Rename(target, candidate); err != nil {
		return "", fmt.Errorf("back up existing file %q: %w", filepath.Base(target), err)
	}
	return candidate, nil
}
