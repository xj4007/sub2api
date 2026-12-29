package service

import (
	"bytes"
	"mime/multipart"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestChatFileIDs(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":[{"type":"text","text":"hi"},{"type":"file","file_id":"file-a"},{"type":"file","file_id":"file-a"}]},
		{"role":"user","content":[{"type":"file","file":{"file_id":"file-b"}}]}
	]}`)
	require.Equal(t, []string{"file-a", "file-b"}, ChatFileIDs(body))

	require.Empty(t, ChatFileIDs([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)))
}

func TestResponsesFileIDs(t *testing.T) {
	body := []byte(`{"input":[
		{"role":"user","content":[{"type":"input_text","text":"hi"},{"type":"input_image","file_id":"file-img"},{"type":"input_file","file_id":"file-doc"}]},
		{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","file_id":"file-tool"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}
	]}`)
	require.Equal(t, []string{"file-img", "file-doc", "file-tool"}, ResponsesFileIDs(body))

	require.Empty(t, ResponsesFileIDs([]byte(`{"input":"plain text"}`)))
}

func TestFileIDsForProtocol(t *testing.T) {
	chat := []byte(`{"messages":[{"role":"user","content":[{"type":"file","file_id":"file-chat"}]}]}`)
	require.Equal(t, []string{"file-chat"}, FileIDsForProtocol(chat, FileRefChat))

	anthropic := []byte(`{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"file","file_id":"file-anth"}}]}]}`)
	require.Equal(t, []string{"file-anth"}, FileIDsForProtocol(anthropic, FileRefAnthropic))
}

func TestDeepseekFileOwnerTTL(t *testing.T) {
	build := func(expires string) (string, []byte) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		require.NoError(t, mw.WriteField("purpose", "text_recognition"))
		if expires != "" {
			require.NoError(t, mw.WriteField("expires_after[seconds]", expires))
		}
		fw, err := mw.CreateFormFile("file", "a.pdf")
		require.NoError(t, err)
		_, err = fw.Write([]byte("%PDF-1.4"))
		require.NoError(t, err)
		require.NoError(t, mw.Close())
		return mw.FormDataContentType(), buf.Bytes()
	}

	contentType, body := build("7200")
	require.Equal(t, 2*time.Hour, DeepseekFileOwnerTTL(contentType, body))

	contentType, body = build("not-a-number")
	require.Equal(t, defaultFileOwnerTTL, DeepseekFileOwnerTTL(contentType, body))

	contentType, body = build("")
	require.Equal(t, defaultFileOwnerTTL, DeepseekFileOwnerTTL(contentType, body))
}
