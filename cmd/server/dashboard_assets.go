package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	dashAssetLogoMaxBytes = 512 << 10 // 512 KiB
	dashAssetBGMaxBytes   = 2 << 20   // 2 MiB
	dashAssetUploadMax    = 3 << 20   // multipart 上限（略大于背景）
)

// dashboardAssetsDir 看板外观资源目录（与配置同卷：data/dashboard-assets）。
func (s *Server) dashboardAssetsDir() string {
	if s == nil || s.cfg == nil || s.cfg.path == "" {
		return filepath.Join("data", "dashboard-assets")
	}
	return filepath.Join(filepath.Dir(s.cfg.path), "dashboard-assets")
}

func dashAssetExtForMIME(ct string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0])) {
	case "image/png":
		return ".png", true
	case "image/jpeg", "image/jpg":
		return ".jpg", true
	case "image/webp":
		return ".webp", true
	case "image/svg+xml":
		return ".svg", true
	default:
		return "", false
	}
}

func dashAssetMIMEForExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	default:
		return "application/octet-stream"
	}
}

func sniffDashAssetMIME(head []byte, declared string) (string, bool) {
	sniffed := http.DetectContentType(head)
	// SVG 常被 sniff 成 text/xml / text/plain
	decl := strings.ToLower(strings.TrimSpace(strings.Split(declared, ";")[0]))
	if decl == "image/svg+xml" {
		low := strings.ToLower(string(head))
		if strings.Contains(low, "<svg") {
			return "image/svg+xml", true
		}
	}
	switch sniffed {
	case "image/png", "image/jpeg", "image/webp":
		return sniffed, true
	}
	if decl == "image/svg+xml" && (sniffed == "text/xml; charset=utf-8" || sniffed == "text/plain; charset=utf-8" || sniffed == "application/xml") {
		low := strings.ToLower(string(head))
		if strings.Contains(low, "<svg") {
			return "image/svg+xml", true
		}
	}
	return "", false
}

func parseDashAssetURL(url string) (dashID, name string, ok bool) {
	url = strings.TrimSpace(url)
	const prefix = "/api/v1/dashboards/assets/"
	if !strings.HasPrefix(url, prefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(url, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		return "", "", false
	}
	dashID, name = parts[0], parts[1]
	if !dashAssetDashIDRe.MatchString(dashID) || !dashAssetNameValid.MatchString(name) {
		return "", "", false
	}
	return dashID, name, true
}

func (s *Server) removeDashAssetFile(dashID, name string) {
	if !dashAssetDashIDRe.MatchString(dashID) || !dashAssetNameValid.MatchString(name) {
		return
	}
	path := filepath.Join(s.dashboardAssetsDir(), dashID, name)
	_ = os.Remove(path)
}

// removeDashboardAssets 删除某看板的全部外观资源目录。
func (s *Server) removeDashboardAssets(dashID string) {
	if !dashAssetDashIDRe.MatchString(dashID) {
		return
	}
	_ = os.RemoveAll(filepath.Join(s.dashboardAssetsDir(), dashID))
}

// handleUploadDashboardAsset POST /api/v1/dashboards/{id}/assets
// multipart: file + kind=logo|background
func (s *Server) handleUploadDashboardAsset(w http.ResponseWriter, r *http.Request) {
	dashID := strings.TrimSpace(r.PathValue("id"))
	if !dashAssetDashIDRe.MatchString(dashID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无效的仪表盘 ID"})
		return
	}
	if _, ok := s.cfg.DashboardByID(dashID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "仪表盘不存在"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, dashAssetUploadMax)
	if err := r.ParseMultipartForm(dashAssetUploadMax); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "上传表单无效或文件过大"})
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.FormValue("kind")))
	var maxBytes int64
	switch kind {
	case "logo":
		maxBytes = dashAssetLogoMaxBytes
	case "background":
		maxBytes = dashAssetBGMaxBytes
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind 须为 logo 或 background"})
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少文件字段 file"})
		return
	}
	defer file.Close()
	if hdr.Size > 0 && hdr.Size > maxBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("文件超过限制（%s 最大 %d KiB）", kind, maxBytes>>10)})
		return
	}
	head := make([]byte, 512)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	mime, ok := sniffDashAssetMIME(head, hdr.Header.Get("Content-Type"))
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "仅支持 PNG / JPEG / WebP / SVG 图片"})
		return
	}
	ext, ok := dashAssetExtForMIME(mime)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "不支持的图片类型"})
		return
	}
	dir := filepath.Join(s.dashboardAssetsDir(), dashID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "无法创建资源目录"})
		return
	}
	// 先回收过期孤儿，再按目录文件数封顶：反复上传却从不保存不能无限占用磁盘。
	if n := s.pruneDashboardAssets(dashID, DashAppearance{}, dashAssetOrphanGrace); n >= dashAssetMaxFilesPerDash {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "该看板待保存的图片过多，请先保存看板外观或稍后再试"})
		return
	}
	name := genToken()[:16] + ext
	if !dashAssetNameValid.MatchString(name) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "资源命名失败"})
		return
	}
	dest := filepath.Join(dir, name)
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "无法写入资源文件"})
		return
	}
	written, err := out.Write(head)
	if err == nil {
		var n64 int64
		n64, err = io.Copy(out, io.LimitReader(file, maxBytes-int64(written)+1))
		written += int(n64)
	}
	_ = out.Close()
	if err != nil {
		_ = os.Remove(dest)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写入资源失败"})
		return
	}
	if int64(written) > maxBytes {
		_ = os.Remove(dest)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("文件超过限制（%s 最大 %d KiB）", kind, maxBytes>>10)})
		return
	}
	url := "/api/v1/dashboards/assets/" + dashID + "/" + name

	// 注意：这里**不再**删除已保存外观指向的旧文件。新 URL 此时只存在于前端表单里，
	// 用户取消、放弃编辑或保存冲突（409）时，存储里的看板仍指向旧文件——上传即删会留下死链。
	// 旧文件在保存成功后由 pruneDashboardAssets 回收。
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": url, "kind": kind, "bytes": written})
}

// dashAssetOrphanGrace 是未被引用的外观文件的保留期：刚上传、尚未随看板保存的文件（或另一位
// 编辑者正在使用的待保存文件）在此期间不会被回收。
const dashAssetOrphanGrace = time.Hour

// dashAssetMaxFilesPerDash 限制单个看板资产目录中的文件数，防止反复上传不保存撑满磁盘。
const dashAssetMaxFilesPerDash = 20

// dashAssetRefName 返回外观 URL 指向本看板资产目录的文件名（非本看板或非法时为空）。
func dashAssetRefName(dashID, u string) string {
	if u == "" {
		return ""
	}
	if oid, oname, ok := parseDashAssetURL(u); ok && oid == dashID {
		return oname
	}
	return ""
}

// pruneDashboardAssets 回收看板资产目录中不再被引用的文件：
//   - prev（保存前的外观）引用、但当前已保存外观不再引用的文件立即删除（替换或清除了 Logo/背景）；
//   - 其余未被引用、且早于 grace 的文件一并删除（反复上传未保存留下的孤儿）。
//
// 引用集合以**删除时刻**存储中的看板为准，绝不删除当前仍被引用的文件；看板已不存在时不动
// （删除看板时 removeDashboardAssets 会整体清理目录）。返回目录中剩余的文件数。
func (s *Server) pruneDashboardAssets(dashID string, prev DashAppearance, grace time.Duration) int {
	if s == nil || s.cfg == nil || !dashAssetDashIDRe.MatchString(dashID) {
		return 0
	}
	if _, ok := s.cfg.DashboardByID(dashID); !ok {
		return 0
	}
	// 引用集合覆盖全部看板（外观 URL 只校验格式，经 API 也可能引用别的看板目录下的文件）。
	keep := map[string]bool{}
	for _, d := range s.cfg.Dashboards() {
		for _, u := range []string{d.Appearance.LogoURL, d.Appearance.BackgroundURL} {
			if n := dashAssetRefName(dashID, u); n != "" {
				keep[n] = true
			}
		}
	}
	replaced := map[string]bool{}
	for _, u := range []string{prev.LogoURL, prev.BackgroundURL} {
		if n := dashAssetRefName(dashID, u); n != "" && !keep[n] {
			replaced[n] = true
		}
	}
	dir := filepath.Join(s.dashboardAssetsDir(), dashID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	now := time.Now()
	remaining := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !dashAssetNameValid.MatchString(name) {
			continue
		}
		if keep[name] {
			remaining++
			continue
		}
		if replaced[name] {
			s.removeDashAssetFile(dashID, name)
			continue
		}
		info, err := e.Info()
		if err == nil && now.Sub(info.ModTime()) >= grace {
			s.removeDashAssetFile(dashID, name)
			continue
		}
		remaining++
	}
	return remaining
}

// handleGetDashboardAsset GET /api/v1/dashboards/assets/{dashID}/{name}
func (s *Server) handleGetDashboardAsset(w http.ResponseWriter, r *http.Request) {
	dashID := strings.TrimSpace(r.PathValue("dashID"))
	name := strings.TrimSpace(r.PathValue("name"))
	if !dashAssetDashIDRe.MatchString(dashID) || !dashAssetNameValid.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.dashboardAssetsDir(), dashID, name)
	// 防止路径穿越（Join 已净化，再校验 Clean 后仍在目录内）
	clean := filepath.Clean(path)
	root := filepath.Clean(filepath.Join(s.dashboardAssetsDir(), dashID))
	if clean != root && !strings.HasPrefix(clean, root+string(os.PathSeparator)) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(clean)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", dashAssetMIMEForExt(filepath.Ext(name)))
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(w, r, name, st.ModTime(), f)
}
