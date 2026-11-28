package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
)

// ============================================================================
// AI 对话·文件/URL 识别（②）
//
// 前端把上传的文件(base64)或一个 URL 交给 POST /hermes/parse，服务端解析成纯文本
// 注入多轮对话上下文。支持：
//   · md/txt/csv/json/log/xml/yaml… → 直读文本
//   · docx / xlsx                    → 标准库 archive/zip + encoding/xml 提取（零依赖）
//   · pdf                            → 轻量纯 Go 库 ledongthuc/pdf 提取
//   · URL                            → 走 SSRF 守卫客户端抓取 + HTML 正文提取
// ============================================================================

const maxExtractChars = 200000 // 注入上下文的文本上限（约 200KB，防止拖垮模型上下文）

// 文档解析的资源上限：解析在达到输出预算时立即停止，而不是全部展开后再截断，
// 防止几 KB 的压缩包（共享字符串被成千上万个单元格引用、超大压缩比条目）把内存撑爆。
const (
	extractOutputBudget   = maxExtractChars + 4096 // 抽取阶段的输出预算（留少量余量用于判定截断）
	zipEntryMaxBytes      = 30 << 20               // 单个 zip 条目解压上限
	zipTotalMaxBytes      = 64 << 20               // 所有 zip 条目解压总量上限
	xlsxMaxSheets         = 50                     // 最多读取的工作表数
	xlsxMaxSharedStrBytes = 64 << 10               // 单个共享字符串 / 单元格值上限
	pdfMaxPages           = 2000                   // 最多抽取的页数
	pdfMaxTreeNodes       = 10000                  // 页面树最多遍历的节点数（防 DAG 指数膨胀）
	pdfMaxTreeDepth       = 64                     // 页面树最大深度（循环引用必然触发此上限）
	pdfMaxContentBytes    = 32 << 20               // 所有页面内容流解压总量上限
	pdfParseTimeout       = 20 * time.Second       // 单次 PDF 解析超时
)

// pdfParseSem 限制同时进行的 PDF 解析数为 1：第三方解析器对畸形输入可能长时间占用 CPU，
// 即便请求已超时返回，卡住的 goroutine 也无法被强制终止，用信号量把影响限定在一个核内。
var pdfParseSem = make(chan struct{}, 1)

// handleSreyunParse 解析上传文件/URL 为纯文本。
func (s *Server) handleSreyunParse(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		Mime string `json:"mime"`
		Data string `json:"data"` // base64 编码的文件内容
		URL  string `json:"url"`  // 或：抓取一个 URL
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 40<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无效请求"})
		return
	}

	var text, kind string
	var err error

	if strings.TrimSpace(req.URL) != "" {
		kind = "url"
		text, err = fetchURLText(req.URL)
	} else {
		raw, e := base64.StdEncoding.DecodeString(strings.TrimSpace(req.Data))
		if e != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "文件解码失败"})
			return
		}
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(req.Name), "."))
		kind = ext
		switch ext {
		case "docx":
			text, err = extractDocx(raw)
		case "xlsx":
			text, err = extractXlsx(raw)
		case "pdf":
			text, err = extractPDF(r.Context(), raw)
		case "md", "markdown", "txt", "text", "csv", "tsv", "json", "log", "xml",
			"yaml", "yml", "ini", "conf", "cfg", "properties", "sql", "sh", "py", "go", "js", "ts", "html", "htm":
			text = string(raw)
		default:
			if looksBinary(raw) {
				writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "暂不支持的文件类型：." + ext})
				return
			}
			text = string(raw) // 未知但看起来是文本 → 当纯文本
		}
	}
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"error": err.Error(), "kind": kind})
		return
	}

	text = strings.TrimSpace(text)
	truncated := false
	if len(text) > maxExtractChars {
		text = utf8Prefix(text, maxExtractChars)
		truncated = true
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": text, "kind": kind, "chars": utf8.RuneCountInString(text), "truncated": truncated})
}

// utf8Prefix 返回 s 不超过 max 字节的前缀，且不会把多字节 UTF-8 字符截成两半。
func utf8Prefix(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// zipBudget 统计一个压缩包内已解压的总字节数，超过 zipTotalMaxBytes 后拒绝继续读取。
type zipBudget struct{ used int64 }

var errZipBudget = errors.New("压缩包解压后体积超出上限")

// read 读取一个 zip 条目：单条目上限 zipEntryMaxBytes，并计入总量预算。
// 先用中央目录声明的 UncompressedSize64 粗筛，再用 LimitReader 兜底（声明值可伪造）。
func (zb *zipBudget) read(f *zip.File) ([]byte, error) {
	remain := int64(zipTotalMaxBytes) - zb.used
	if remain <= 0 || f.UncompressedSize64 > uint64(zipTotalMaxBytes) {
		return nil, errZipBudget
	}
	limit := int64(zipEntryMaxBytes)
	if remain < limit {
		limit = remain
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, limit))
	zb.used += int64(len(raw))
	if err != nil && len(raw) == 0 {
		return nil, err
	}
	return raw, nil
}

// ---- docx（WordprocessingML）----

func extractDocx(b []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return "", fmt.Errorf("docx 不是有效的 zip：%v", err)
	}
	var zb zipBudget
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			raw, err := zb.read(f)
			if err != nil {
				return "", err
			}
			return docxXMLToText(raw, extractOutputBudget), nil
		}
	}
	return "", fmt.Errorf("docx 缺少 word/document.xml")
}

// docxXMLToText：<w:t> 是文字，</w:p> 段落换行，<w:tab/> 制表，<w:br>/<w:cr> 硬换行。
// 输出达到 limit 字节即停止解析。
func docxXMLToText(raw []byte, limit int) string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var sb strings.Builder
	inText := false
	for sb.Len() < limit {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inText = true
			case "tab":
				sb.WriteByte('\t')
			case "br", "cr":
				sb.WriteByte('\n')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				sb.WriteByte('\n')
			}
		case xml.CharData:
			if inText {
				sb.Write(t)
			}
		}
	}
	return sb.String()
}

// ---- xlsx（SpreadsheetML）----

func extractXlsx(b []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return "", fmt.Errorf("xlsx 不是有效的 zip：%v", err)
	}
	var zb zipBudget
	var shared []string
	for _, f := range zr.File {
		if f.Name == "xl/sharedStrings.xml" {
			if raw, e := zb.read(f); e == nil {
				shared = parseSharedStrings(raw)
			}
			break
		}
	}
	var sb strings.Builder
	got := false
	sheets := 0
	for _, f := range zr.File {
		if sb.Len() >= extractOutputBudget || sheets >= xlsxMaxSheets {
			break
		}
		if strings.HasPrefix(f.Name, "xl/worksheets/sheet") && strings.HasSuffix(f.Name, ".xml") {
			sheets++
			raw, e := zb.read(f)
			if e != nil {
				if errors.Is(e, errZipBudget) {
					break
				}
				continue
			}
			sb.WriteString(parseSheet(raw, shared, extractOutputBudget-sb.Len()))
			sb.WriteByte('\n')
			got = true
		}
	}
	if !got {
		return "", fmt.Errorf("xlsx 缺少 worksheet")
	}
	return sb.String(), nil
}

// parseSharedStrings：每个 <si> 是一个共享字符串（富文本可能含多个 <t>）。
// 单个共享字符串最多保留 xlsxMaxSharedStrBytes 字节：共享字符串可被大量单元格反复引用，
// 不设上限会被放大成 GB 级输出。
func parseSharedStrings(raw []byte) []string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var out []string
	var cur strings.Builder
	inSi, inT := false, false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "si" {
				inSi = true
				cur.Reset()
			} else if t.Name.Local == "t" && inSi {
				inT = true
			}
		case xml.EndElement:
			if t.Name.Local == "t" {
				inT = false
			} else if t.Name.Local == "si" {
				inSi = false
				out = append(out, cur.String())
			}
		case xml.CharData:
			if inT && cur.Len() < xlsxMaxSharedStrBytes {
				cur.WriteString(utf8Prefix(string(t), xlsxMaxSharedStrBytes-cur.Len()))
			}
		}
	}
	return out
}

// parseSheet：逐行逐格，t="s" 的格值是共享字符串下标，其余是直接值；制表符分隔、行末换行。
// 输出达到 limit 字节即停止解析。
func parseSheet(raw []byte, shared []string, limit int) string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var sb strings.Builder
	cellType := ""
	inV := false
	var vbuf strings.Builder
	firstCell := true
	for sb.Len() < limit {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				firstCell = true
			case "c":
				cellType = ""
				for _, a := range t.Attr {
					if a.Name.Local == "t" {
						cellType = a.Value
					}
				}
			case "v":
				inV = true
				vbuf.Reset()
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inV = false
				val := vbuf.String()
				if cellType == "s" {
					if idx, ok := atoiSafe(val); ok && idx >= 0 && idx < len(shared) {
						val = shared[idx]
					}
				}
				if !firstCell {
					sb.WriteByte('\t')
				}
				sb.WriteString(val)
				firstCell = false
			case "row":
				sb.WriteByte('\n')
			}
		case xml.CharData:
			if inV && vbuf.Len() < xlsxMaxSharedStrBytes {
				vbuf.Write(t)
			}
		}
	}
	return sb.String()
}

// ---- pdf ----

// extractPDF 用 ledongthuc/pdf 提取纯文本。
//
// 该库对畸形 PDF 既可能 panic（recover 兜住），也可能陷入死循环（例如 /Kids [] /Count 1
// 的页面树，或 Kids 引用祖先节点时库的 Page(n) 永不退出）。因此：
//   - 不调用库的 GetPlainText/Page(n)，而是自行有界遍历页面树（深度/节点/页数上限），
//     并检查每页 Parent 继承链有界、内容流解压总量有界，再逐页抽取；
//   - 解析放到独立 goroutine 中执行，带超时与全局信号量（同一时刻至多 1 个 PDF 在解析）。
func extractPDF(ctx context.Context, b []byte) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(pdfParseTimeout)
	defer timer.Stop()
	select {
	case pdfParseSem <- struct{}{}:
	case <-ctx.Done():
		return "", fmt.Errorf("pdf 解析已取消")
	case <-timer.C:
		return "", fmt.Errorf("pdf 解析繁忙，请稍后重试")
	}
	type result struct {
		text string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		// 信号量只在解析真正结束时释放：超时返回的请求不会让卡住的解析继续堆积。
		defer func() { <-pdfParseSem }()
		t, e := extractPDFSync(b)
		ch <- result{t, e}
	}()
	select {
	case res := <-ch:
		return res.text, res.err
	case <-ctx.Done():
		return "", fmt.Errorf("pdf 解析已取消")
	case <-timer.C:
		return "", fmt.Errorf("pdf 解析超时")
	}
}

// extractPDFSync 同步执行 PDF 抽取（调用方负责超时与并发控制）。
func extractPDFSync(b []byte) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("pdf 解析异常：%v", r)
			text = ""
		}
	}()
	rd, e := pdf.NewReader(bytes.NewReader(b), int64(len(b)))
	if e != nil {
		return "", fmt.Errorf("pdf 打开失败：%v", e)
	}
	pages, e := pdfCollectPages(rd)
	if e != nil {
		return "", e
	}
	fonts := make(map[string]*pdf.Font)
	var sb strings.Builder
	for _, p := range pages {
		if sb.Len() >= extractOutputBudget {
			break
		}
		for _, name := range p.Fonts() { // 缓存字体，避免逐页重复解析字符映射
			if _, ok := fonts[name]; !ok {
				f := p.Font(name)
				fonts[name] = &f
			}
		}
		t, e := p.GetPlainText(fonts)
		if e != nil {
			return "", fmt.Errorf("pdf 文本提取失败：%v", e)
		}
		sb.WriteString(t)
	}
	return sb.String(), nil
}

var errPDFMalformed = errors.New("pdf 页面树结构异常（可能存在循环引用），已拒绝解析")

// pdfCollectPages 有界遍历页面树，按文档顺序返回叶子页面：
//   - 深度超过 pdfMaxTreeDepth 或节点数超过 pdfMaxTreeNodes 视为畸形（循环引用必然触发其一）；
//   - 叶子页数达到 pdfMaxPages 后停止收集（文本输出本身也有预算）；
//   - 每页的 Parent 继承链必须有界（库查找继承的 Resources 时遇到 Parent 环会死循环）；
//   - 内容流解压总量不得超过 pdfMaxContentBytes（防 flate 炸弹撑爆内存）。
func pdfCollectPages(rd *pdf.Reader) ([]pdf.Page, error) {
	root := rd.Trailer().Key("Root").Key("Pages")
	if root.Key("Type").Name() != "Pages" {
		return nil, fmt.Errorf("pdf 缺少页面树")
	}
	var pages []pdf.Page
	nodes := 0
	var contentBytes int64
	var walk func(v pdf.Value, depth int) error
	walk = func(v pdf.Value, depth int) error {
		if len(pages) >= pdfMaxPages {
			return nil
		}
		nodes++
		if nodes > pdfMaxTreeNodes || depth > pdfMaxTreeDepth {
			return errPDFMalformed
		}
		switch v.Key("Type").Name() {
		case "Pages":
			kids := v.Key("Kids")
			for i := 0; i < kids.Len(); i++ {
				if err := walk(kids.Index(i), depth+1); err != nil {
					return err
				}
			}
		case "Page":
			if !pdfInheritChainBounded(v) {
				return errPDFMalformed
			}
			if c := v.Key("Contents"); c.Kind() == pdf.Stream {
				rc := c.Reader()
				n, _ := io.Copy(io.Discard, io.LimitReader(rc, pdfMaxContentBytes-contentBytes+1))
				rc.Close()
				contentBytes += n
				if contentBytes > pdfMaxContentBytes {
					return fmt.Errorf("pdf 页面内容解压后体积超出上限")
				}
			}
			pages = append(pages, pdf.Page{V: v})
		}
		return nil
	}
	if err := walk(root, 0); err != nil {
		return nil, err
	}
	return pages, nil
}

// pdfInheritChainBounded 检查页面向上查找 Resources 的 Parent 链在 pdfMaxTreeDepth 跳内终止。
func pdfInheritChainBounded(v pdf.Value) bool {
	for hops := 0; hops <= pdfMaxTreeDepth; hops++ {
		if v.IsNull() || !v.Key("Resources").IsNull() {
			return true
		}
		v = v.Key("Parent")
	}
	return false
}

// ---- URL ----

var (
	reScriptStyle = regexp.MustCompile(`(?is)<(script|style|noscript)[^>]*>.*?</(script|style|noscript)>`)
	reTag         = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaces      = regexp.MustCompile(`[ \t]+`)
	reBlankLines  = regexp.MustCompile(`\n{3,}`)
)

// fetchURLText 用 SSRF 守卫客户端抓取 URL 并提取正文文本。
func fetchURLText(rawurl string) (string, error) {
	rawurl = strings.TrimSpace(rawurl)
	if !strings.HasPrefix(rawurl, "http://") && !strings.HasPrefix(rawurl, "https://") {
		rawurl = "https://" + rawurl
	}
	client := newGuardedHTTPClient(15 * time.Second) // SSRF 守卫：拒云元数据/链路本地
	resp, err := client.Get(rawurl)
	if err != nil {
		return "", fmt.Errorf("抓取失败：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("抓取返回 HTTP %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "html") || bytes.Contains(bytes.ToLower(raw), []byte("<html")) || bytes.Contains(bytes.ToLower(raw), []byte("<body")) {
		return htmlToText(string(raw)), nil
	}
	return string(raw), nil
}

// htmlToText：去 script/style、去标签、解实体、压空白。
func htmlToText(h string) string {
	h = reScriptStyle.ReplaceAllString(h, " ")
	h = reTag.ReplaceAllString(h, " ")
	h = html.UnescapeString(h)
	h = reSpaces.ReplaceAllString(h, " ")
	h = reBlankLines.ReplaceAllString(h, "\n\n")
	return strings.TrimSpace(h)
}

// looksBinary 粗判是否二进制（含 NUL 或大量不可打印字符）。
func looksBinary(b []byte) bool {
	n := len(b)
	if n > 4096 {
		n = 4096
	}
	nonPrint := 0
	for i := 0; i < n; i++ {
		c := b[i]
		if c == 0 {
			return true
		}
		if c < 9 || (c > 13 && c < 32) {
			nonPrint++
		}
	}
	return n > 0 && nonPrint*100/n > 30
}
