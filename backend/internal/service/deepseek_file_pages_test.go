package service

import (
	"archive/zip"
	"bytes"
	"mime/multipart"
	"testing"

	"github.com/stretchr/testify/require"
)

func deepseekTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func deepseekTestUploadBody(t *testing.T, purpose, filename string, file []byte) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("purpose", purpose))
	fw, err := mw.CreateFormFile("file", filename)
	require.NoError(t, err)
	_, err = fw.Write(file)
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	return mw.FormDataContentType(), buf.Bytes()
}

func TestDeepseekDocumentParsePurpose(t *testing.T) {
	require.True(t, DeepseekDocumentParsePurpose("text_recognition"))
	require.True(t, DeepseekDocumentParsePurpose("rich_layout_recognition"))
	require.True(t, DeepseekDocumentParsePurpose(" text_recognition "))
	require.False(t, DeepseekDocumentParsePurpose("user_data"))
	require.False(t, DeepseekDocumentParsePurpose(""))
}

func TestDeepseekFileParsePagesDocx(t *testing.T) {
	docx := deepseekTestZip(t, map[string]string{
		"docProps/app.xml":    `<Properties><Pages>3</Pages></Properties>`,
		"word/document.xml":   `<w:document/>`,
		"[Content_Types].xml": `<Types/>`,
	})
	contentType, body := deepseekTestUploadBody(t, "text_recognition", "report.docx", docx)
	purpose, pages := DeepseekFileParsePages(contentType, body)
	require.Equal(t, "text_recognition", purpose)
	require.Equal(t, 3, pages)
}

func TestDeepseekFileParsePagesPptx(t *testing.T) {
	pptx := deepseekTestZip(t, map[string]string{
		"ppt/slides/slide1.xml": `<p:sld/>`,
		"ppt/slides/slide2.xml": `<p:sld/>`,
		"ppt/slides/slide3.xml": `<p:sld/>`,
	})
	contentType, body := deepseekTestUploadBody(t, "rich_layout_recognition", "deck.pptx", pptx)
	purpose, pages := DeepseekFileParsePages(contentType, body)
	require.Equal(t, "rich_layout_recognition", purpose)
	require.Equal(t, 3, pages)
}

func TestDeepseekFileParsePagesUserDataIsFree(t *testing.T) {
	docx := deepseekTestZip(t, map[string]string{
		"docProps/app.xml": `<Properties><Pages>3</Pages></Properties>`,
	})
	contentType, body := deepseekTestUploadBody(t, "user_data", "report.docx", docx)
	purpose, pages := DeepseekFileParsePages(contentType, body)
	require.Equal(t, "user_data", purpose)
	require.Zero(t, pages)
}

func TestDeepseekFileParsePagesFallsBackToOnePage(t *testing.T) {
	// 非 PDF/Office 且扩展名不可识别时按 1 页保守计费，避免文档解析免费。
	contentType, body := deepseekTestUploadBody(t, "text_recognition", "scan.bin", []byte("not a known document"))
	_, pages := DeepseekFileParsePages(contentType, body)
	require.Equal(t, 1, pages)
}

func TestDeepseekCountPDFPageObjectsFallback(t *testing.T) {
	data := []byte("<< /Type /Page /MediaBox [0 0 200 200] >> << /Type /Page /MediaBox [0 0 200 200] >> << /Type /Pages /Count 2 >>")
	require.Equal(t, 2, deepseekCountPDFPageObjects(bytes.NewReader(data)))

	// 文档目的 + 非空 PDF 内容，即使解析失败也至少按 1 页计费。
	contentType, body := deepseekTestUploadBody(t, "text_recognition", "x.pdf", []byte("%PDF-1.4 broken"))
	_, pages := DeepseekFileParsePages(contentType, body)
	require.Equal(t, 1, pages)
}
