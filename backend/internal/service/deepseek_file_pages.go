package service

import (
	"archive/zip"
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"rsc.io/pdf"
)

const (
	// DeepseekFileParseMaxPages 是 DeepSeek 官方单文件解析页数上限。
	DeepseekFileParseMaxPages = 1000
	// deepseekFileParseMaxFileBytes 是本地统计页数时允许写入临时文件的最大字节数
	// （官方文档上传上限 100 MiB）。
	deepseekFileParseMaxFileBytes = 100 << 20
)

var (
	pdfPageObjectPattern = regexp.MustCompile(`/Type\s*/Page[^s]`)
	docxPagesPattern     = regexp.MustCompile(`<Pages>(\d+)</Pages>`)
	docxPageBreakPattern = regexp.MustCompile(`w:br[^>]*w:type="page"`)
	pptxSlidesPattern    = regexp.MustCompile(`<Slides>(\d+)</Slides>`)
)

// DeepseekDocumentParsePurpose 报告某个 purpose 是否属于“文件解析”计费范围。
// 官方口径：text_recognition / rich_layout_recognition 按页计费；user_data
// （图片、纯文本、表格、电子书）不计费。
func DeepseekDocumentParsePurpose(purpose string) bool {
	switch strings.TrimSpace(purpose) {
	case "text_recognition", "rich_layout_recognition":
		return true
	default:
		return false
	}
}

// DeepseekFileParsePages 从 /v1/files 上传请求体（multipart/form-data）中提取
// purpose 与解析页数，用于“文件解析按页计费”。只对 text_recognition /
// rich_layout_recognition 返回非零页数；user_data 及其它用途返回 0（免费）。
//
// 官方上传响应不返回页数，只能由网关本地统计：PDF 用 PDF 解析器（失败回退到
// /Type /Page 扫描）；DOCX 读 docProps/app.xml 的 <Pages>（缺失时按分页符+1
// 估算）；PPTX 数幻灯片；图片与旧版二进制 Office 按 1 页保守计费。
func DeepseekFileParsePages(contentType string, body []byte) (string, int) {
	if len(body) == 0 {
		return "", 0
	}
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "", 0
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return "", 0
	}

	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	purpose := ""
	pages := 0
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return purpose, 0
		}
		name := part.FormName()
		if name == "purpose" {
			data, _ := io.ReadAll(io.LimitReader(part, 128))
			purpose = strings.TrimSpace(string(data))
			_ = part.Close()
			continue
		}
		if name == "file" && pages == 0 {
			// 只有文档解析用途才需要统计页数：user_data（图片/文本/表格/电子书）
			// 免费，直接丢弃文件分片，避免为免费上传写临时文件。
			if DeepseekDocumentParsePurpose(purpose) {
				filename := part.FileName()
				pages = deepseekFilePagesFromPart(part, filename)
			}
		}
		_ = part.Close()
	}

	if !DeepseekDocumentParsePurpose(purpose) {
		return purpose, 0
	}
	if pages < 1 {
		// 文档解析成功即至少按 1 页计费，避免非标准文件结构导致整单免费。
		pages = 1
	}
	if pages > DeepseekFileParseMaxPages {
		pages = DeepseekFileParseMaxPages
	}
	return purpose, pages
}

// deepseekFilePagesFromPart 把文件字段写入临时文件后统计页数，避免把大文件整体
// 复制到内存（请求体本身已在内存中）。
func deepseekFilePagesFromPart(r io.Reader, filename string) int {
	f, err := os.CreateTemp("", "deepseek-file-parse-*")
	if err != nil {
		return 0
	}
	path := f.Name()
	defer func() {
		_ = f.Close()
		_ = os.Remove(path)
	}()
	written, err := io.Copy(f, io.LimitReader(r, deepseekFileParseMaxFileBytes+1))
	if err != nil || written <= 0 {
		return 0
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil || size <= 0 {
		return 0
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0
	}

	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".pdf":
		return deepseekPDFPageCount(f, size)
	case ".docx":
		if n := deepseekDocxPageCount(f, size); n > 0 {
			return n
		}
		return 1
	case ".pptx":
		if n := deepseekPptxPageCount(f, size); n > 0 {
			return n
		}
		return 1
	case ".doc", ".ppt":
		// 旧版二进制格式无法可靠提取页数，按 1 页保守计费。
		return 1
	}

	// 扩展名缺失或不可信时按文件头判断。
	magic := make([]byte, 512)
	n, _ := f.ReadAt(magic, 0)
	magic = magic[:n]
	switch {
	case bytes.HasPrefix(magic, []byte("%PDF-")):
		return deepseekPDFPageCount(f, size)
	case bytes.HasPrefix(magic, []byte("PK\x03\x04")):
		if deepseekZipHasPrefix(f, size, "word/") {
			if n := deepseekDocxPageCount(f, size); n > 0 {
				return n
			}
		}
		if deepseekZipHasPrefix(f, size, "ppt/") {
			if n := deepseekPptxPageCount(f, size); n > 0 {
				return n
			}
		}
		return 1
	case bytes.HasPrefix(magic, []byte{0xD0, 0xCF, 0x11, 0xE0}):
		return 1
	case strings.HasPrefix(http.DetectContentType(magic), "image/"):
		return 1
	default:
		return 1
	}
}

// deepseekPDFPageCount 优先用 PDF 解析器精确取页数，失败时回退到扫描页面对象。
func deepseekPDFPageCount(f *os.File, size int64) int {
	pages := 0
	func() {
		defer func() { _ = recover() }()
		reader, err := pdf.NewReader(f, size)
		if err == nil && reader != nil {
			pages = reader.NumPage()
		}
	}()
	if pages > 0 {
		return pages
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0
	}
	return deepseekCountPDFPageObjects(f)
}

// deepseekCountPDFPageObjects 是 PDF 解析失败时的兜底：扫描 /Type /Page。
func deepseekCountPDFPageObjects(r io.Reader) int {
	const maxScanBytes = 64 << 20
	data, err := io.ReadAll(io.LimitReader(r, maxScanBytes))
	if err != nil || len(data) == 0 {
		return 0
	}
	return len(pdfPageObjectPattern.FindAll(data, -1))
}

func deepseekZipReader(f *os.File, size int64) (*zip.Reader, error) {
	return zip.NewReader(f, size)
}

func deepseekZipHasPrefix(f *os.File, size int64, prefix string) bool {
	zr, err := deepseekZipReader(f, size)
	if err != nil {
		return false
	}
	for _, file := range zr.File {
		if strings.HasPrefix(file.Name, prefix) {
			return true
		}
	}
	return false
}

func deepseekReadZipFile(zr *zip.Reader, name string, limit int64) ([]byte, bool) {
	for _, file := range zr.File {
		if file.Name != name {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return nil, false
		}
		defer func() { _ = rc.Close() }()
		data, err := io.ReadAll(io.LimitReader(rc, limit))
		if err != nil {
			return nil, false
		}
		return data, true
	}
	return nil, false
}

// deepseekDocxPageCount 读取 docProps/app.xml 的 <Pages>（Word 保存时写入的渲染
// 页数）；缺失时按 document.xml 中的显式分页符 +1 估算。
func deepseekDocxPageCount(f *os.File, size int64) int {
	zr, err := deepseekZipReader(f, size)
	if err != nil {
		return 0
	}
	if data, ok := deepseekReadZipFile(zr, "docProps/app.xml", 1<<20); ok {
		if match := docxPagesPattern.FindSubmatch(data); len(match) == 2 {
			if pages, err := strconv.Atoi(string(match[1])); err == nil && pages > 0 {
				return pages
			}
		}
	}
	if data, ok := deepseekReadZipFile(zr, "word/document.xml", 8<<20); ok {
		return len(docxPageBreakPattern.FindAll(data, -1)) + 1
	}
	return 0
}

// deepseekPptxPageCount 数幻灯片文件；缺失时读 app.xml 的 <Slides>。
func deepseekPptxPageCount(f *os.File, size int64) int {
	zr, err := deepseekZipReader(f, size)
	if err != nil {
		return 0
	}
	slides := 0
	for _, file := range zr.File {
		name := strings.ToLower(file.Name)
		if strings.HasPrefix(name, "ppt/slides/slide") && strings.HasSuffix(name, ".xml") {
			slides++
		}
	}
	if slides > 0 {
		return slides
	}
	if data, ok := deepseekReadZipFile(zr, "docProps/app.xml", 1<<20); ok {
		if match := pptxSlidesPattern.FindSubmatch(data); len(match) == 2 {
			if n, err := strconv.Atoi(string(match[1])); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}
