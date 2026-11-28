package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// 共享字符串被大量单元格反复引用时，抽取必须在输出预算处停止，而不是展开成数百 MB。
func TestExtractXlsxSharedStringExpansionBounded(t *testing.T) {
	big := strings.Repeat("A", 1<<20) // 1MB 共享字符串（压缩后约 1KB）
	shared := `<sst><si><t>` + big + `</t></si></sst>`
	var sheet strings.Builder
	sheet.WriteString(`<worksheet><sheetData>`)
	for i := 0; i < 200; i++ { // 旧实现会展开为约 200MB
		sheet.WriteString(`<row><c t="s"><v>0</v></c></row>`)
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	files := map[string]string{"xl/sharedStrings.xml": shared}
	for i := 1; i <= 120; i++ { // 大量工作表也只读取有限个
		files[fmt.Sprintf("xl/worksheets/sheet%d.xml", i)] = sheet.String()
	}
	b := zipBytes(t, files)
	got, err := extractXlsx(b)
	if err != nil {
		t.Fatal(err)
	}
	if max := extractOutputBudget + 2*xlsxMaxSharedStrBytes; len(got) > max {
		t.Fatalf("xlsx 抽取输出未受限：%d 字节 > %d", len(got), max)
	}
	if len(got) <= maxExtractChars {
		t.Fatalf("输出应达到预算以便上层标记截断，实际 %d", len(got))
	}
}

func TestParseSharedStringsCapsEachString(t *testing.T) {
	big := strings.Repeat("字", 100000) // 300KB，多字节字符
	out := parseSharedStrings([]byte(`<sst><si><t>` + big + `</t></si><si><t>ok</t></si></sst>`))
	if len(out) != 2 || out[1] != "ok" {
		t.Fatalf("共享字符串下标错乱: %d", len(out))
	}
	if len(out[0]) > xlsxMaxSharedStrBytes || !utf8.ValidString(out[0]) {
		t.Fatalf("单个共享字符串未截断或截断出非法 UTF-8: len=%d", len(out[0]))
	}
}

func TestDocxXMLToTextStopsAtLimit(t *testing.T) {
	var doc strings.Builder
	for i := 0; i < 5000; i++ {
		doc.WriteString(`<w:p><w:r><w:t>` + strings.Repeat("x", 100) + `</w:t></w:r></w:p>`)
	}
	got := docxXMLToText([]byte(`<w:document xmlns:w="x"><w:body>`+doc.String()+`</w:body></w:document>`), 1000)
	if len(got) > 1200 {
		t.Fatalf("docx 抽取未在预算处停止: %d", len(got))
	}
}

func TestUTF8Prefix(t *testing.T) {
	s := "ab中文"
	for max := 0; max <= len(s)+1; max++ {
		p := utf8Prefix(s, max)
		if len(p) > max || !utf8.ValidString(p) || !strings.HasPrefix(s, p) {
			t.Fatalf("utf8Prefix(%q,%d)=%q", s, max, p)
		}
	}
}

// buildTestPDF 由对象体列表（第 i 个为对象 i+1）合成一个带正确 xref 偏移的最小 PDF。
func buildTestPDF(objs []string) []byte {
	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	offs := make([]int, len(objs))
	for i, o := range objs {
		offs[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n", len(objs)+1)
	b.WriteString("0000000000 65535 f \n")
	for _, off := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return []byte(b.String())
}

// runPDFWithDeadline 在限定时间内执行 extractPDF；超时说明解析陷入死循环。
func runPDFWithDeadline(t *testing.T, b []byte) (string, error) {
	t.Helper()
	type res struct {
		s   string
		err error
	}
	ch := make(chan res, 1)
	go func() {
		s, err := extractPDF(context.Background(), b)
		ch <- res{s, err}
	}()
	select {
	case r := <-ch:
		return r.s, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("pdf 解析未在期限内结束（疑似死循环）")
		return "", nil
	}
}

func TestExtractPDFNormalText(t *testing.T) {
	content := "BT /F1 12 Tf 72 712 Td (Hello PDF) Tj ET"
	b := buildTestPDF([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	})
	got, err := runPDFWithDeadline(t, b)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Hello PDF") {
		t.Fatalf("正常 PDF 文本未抽取: %q", got)
	}
}

func TestExtractPDFEmptyKidsWithCountDoesNotHang(t *testing.T) {
	b := buildTestPDF([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [] /Count 1 >>",
	})
	got, err := runPDFWithDeadline(t, b)
	if err == nil && got != "" {
		t.Fatalf("空页面树不应产生文本: %q", got)
	}
}

func TestExtractPDFSelfReferencingKidsRejected(t *testing.T) {
	b := buildTestPDF([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [2 0 R] /Count 1 >>",
	})
	if _, err := runPDFWithDeadline(t, b); err == nil {
		t.Fatal("自引用 Kids 的页面树应被拒绝")
	}
}

func TestExtractPDFParentCycleRejected(t *testing.T) {
	b := buildTestPDF([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 3 0 R >>", // 无 Resources，Parent 指向自身
	})
	if _, err := runPDFWithDeadline(t, b); err == nil {
		t.Fatal("Parent 环应被拒绝")
	}
}
