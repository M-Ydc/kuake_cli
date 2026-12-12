package sdk

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// puusRefreshInterval 是 __puus 的主动刷新阈值。
//
// __puus 是夸克会话票据，有效期约 3 小时。下载直链的签名基于申请链接时的 Cookie 生成，
// 票据过期后取流会被上游拒绝（403）或降级，表现为「下载大文件下到一半越来越慢直至失败」。
// 阈值取 100 分钟，留出安全余量，与 Alist 官方夸克驱动的做法一致。
const puusRefreshInterval = 100 * time.Minute

// cookieSnapshot 返回 Cookie 字典的副本。
// 所有在锁外持有 Cookie 的路径（分片 worker、直链申请）都必须使用副本，
// 避免与 mergeResponseCookies / refreshPuus 的写入产生 map 并发读写。
func (qc *QuarkClient) cookieSnapshot() map[string]string {
	qc.cookieMutex.RLock()
	defer qc.cookieMutex.RUnlock()
	out := make(map[string]string, len(qc.cookies))
	for k, v := range qc.cookies {
		out[k] = v
	}
	return out
}

// cookieHeaderFrom 按名称排序拼出 Cookie 头，保证同一组 Cookie 生成稳定字符串，
// 便于调试比对，也避免 map 遍历顺序造成无意义的请求差异。
func cookieHeaderFrom(cookies map[string]string) string {
	names := make([]string, 0, len(cookies))
	for k := range cookies {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		parts = append(parts, k+"="+cookies[k])
	}
	return strings.Join(parts, "; ")
}

// cookieHeader 返回当前会话的 Cookie 头。
func (qc *QuarkClient) cookieHeader() string {
	return cookieHeaderFrom(qc.cookieSnapshot())
}

// mergeResponseCookies 吸收服务端在响应头里重新下发的 __puus。
//
// 只吸收 __puus：__pus 是长期登录票据，覆盖它反而可能让会话失效。
func (qc *QuarkClient) mergeResponseCookies(resp *http.Response) {
	if resp == nil {
		return
	}
	var fresh string
	for _, c := range resp.Cookies() {
		if c.Name == "__puus" && c.Value != "" {
			fresh = c.Value
		}
	}
	if fresh == "" {
		return
	}
	qc.cookieMutex.Lock()
	if qc.cookies == nil {
		qc.cookies = make(map[string]string)
	}
	changed := qc.cookies["__puus"] != fresh
	if changed {
		qc.cookies["__puus"] = fresh
	}
	qc.cookieMutex.Unlock()
	if changed {
		qc.puusCheckedAt = time.Now()
		if qc.Debug {
			fmt.Fprintf(os.Stderr, "[调试] __puus 已由响应头更新\n")
		}
	}
}

// refreshPuus 主动换取新的 __puus。
//
// 夸克服务端只在请求「缺失 __puus 字段」时才重新下发该 Cookie，因此这里刻意剔除它再请求
// 轻量的 /config 接口；响应里的新值由 mergeResponseCookies 吸收回来。失败时保留旧值，
// 因为旧票据可能仍在有效期内，贸然清空会让后续所有请求失去登录态。
func (qc *QuarkClient) refreshPuus() error {
	stripped := qc.cookieSnapshot()
	if _, ok := stripped["__puus"]; !ok {
		// 本地本来就没有 __puus（例如只配置了 __pus）：刷新请求不会带来会员身份，
		// 交给 warnDownloadCookieIncomplete 提示用户补全 Cookie。
		return nil
	}
	delete(stripped, "__puus")

	reqURL := qc.baseURL + DRIVE_CONFIG
	parsed, err := url.Parse(reqURL)
	if err != nil {
		return err
	}
	query := parsed.Query()
	query.Set("pr", "ucpro")
	query.Set("fr", "pc")
	parsed.RawQuery = query.Encode()

	_, err = qc.makeRequest("GET", parsed.String(), nil, map[string]string{
		"Cookie": cookieHeaderFrom(stripped),
	}, true)
	if err != nil {
		return err
	}
	qc.cookieMutex.RLock()
	refreshed := qc.cookies["__puus"] != ""
	qc.cookieMutex.RUnlock()
	if !refreshed {
		return nil
	}
	qc.puusCheckedAt = time.Now()
	return nil
}

// ensureFreshPuus 在阈值之外刷新 __puus，失败只记录不阻断。
// 下载入口调用，保证一次长传输不会因为票据到期中途掉档。
func (qc *QuarkClient) ensureFreshPuus() {
	qc.puusMutex.Lock()
	defer qc.puusMutex.Unlock()
	if time.Since(qc.puusCheckedAt) < puusRefreshInterval {
		return
	}
	if err := qc.refreshPuus(); err != nil {
		if qc.Debug {
			// 不输出 Cookie 值，只说明刷新未成功；旧票据可能仍然有效，不该因此中断下载。
			fmt.Fprintf(os.Stderr, "[调试] __puus 刷新失败，沿用现有会话: %v\n", err)
		}
		return
	}
	qc.puusCheckedAt = time.Now()
}
