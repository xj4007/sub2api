package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type fileOwnerPinAccountRepo struct {
	service.AccountRepository
	accounts map[int64]*service.Account
	err      error
}

func (r *fileOwnerPinAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	if r.err != nil {
		return nil, r.err
	}
	if account, ok := r.accounts[id]; ok {
		return account, nil
	}
	return nil, errors.New("account not found")
}

func newFileOwnerPinContext(t *testing.T, platform string, userID int64, body string) (*gin.Context, *httptest.ResponseRecorder, *service.APIKey) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	groupID := int64(26)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	apiKey := &service.APIKey{
		ID: 5101, UserID: userID, GroupID: &groupID,
		Group: &service.Group{ID: groupID, Platform: platform},
		User:  &service.User{ID: userID},
	}
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID, Concurrency: 1})
	return c, rec, apiKey
}

// 文件归属硬钉解析：可用账号放行并写入上下文；停用/无余额、他人文件、未绑定、
// 缓存故障分别给出明确状态码与“重新上传”提示。
func TestResolveFileOwnerPin(t *testing.T) {
	const requester = int64(6101)
	chatBody := func(id string) string {
		return `{"messages":[{"role":"user","content":[{"type":"file","file_id":"` + id + `"}]}]}`
	}

	cases := []struct {
		name        string
		platform    string
		fileID      string
		cacheErr    error
		paused      bool
		wantReject  bool
		wantStatus  int
		wantMessage string
		wantPinned  int64
	}{
		{
			name:       "available owner is pinned",
			platform:   service.PlatformDeepseek,
			fileID:     "file_own",
			wantPinned: 63,
		},
		{
			name:        "paused owner asks for re-upload",
			platform:    service.PlatformDeepseek,
			fileID:      "file_paused",
			paused:      true,
			wantReject:  true,
			wantStatus:  http.StatusBadRequest,
			wantMessage: "Please re-upload the file",
		},
		{
			name:        "foreign file is forbidden",
			platform:    service.PlatformDeepseek,
			fileID:      "file_foreign",
			wantReject:  true,
			wantStatus:  http.StatusForbidden,
			wantMessage: "file_id belongs to another user",
		},
		{
			name:        "unbound file on deepseek group asks for re-upload",
			platform:    service.PlatformDeepseek,
			fileID:      "file_unknown",
			wantReject:  true,
			wantStatus:  http.StatusBadRequest,
			wantMessage: "not bound to this gateway",
		},
		{
			name:       "unbound file on composite group falls through",
			platform:   service.PlatformComposite,
			fileID:     "file_unknown",
			wantPinned: 0,
		},
		{
			name:        "cache failure is retryable",
			platform:    service.PlatformDeepseek,
			fileID:      "file_own",
			cacheErr:    errors.New("redis down"),
			wantReject:  true,
			wantStatus:  http.StatusServiceUnavailable,
			wantMessage: "temporarily unavailable",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			cache := &handlerFileOwnerCache{entries: map[string]handlerFileOwnerEntry{
				"file_own":    {ownerUserID: requester, accountID: 63, platform: service.PlatformDeepseek},
				"file_paused": {ownerUserID: requester, accountID: 64, platform: service.PlatformDeepseek},
				"file_foreign": {
					ownerUserID: requester + 1,
					accountID:   63, platform: service.PlatformDeepseek,
				},
			}, getErr: tt.cacheErr}
			repo := &fileOwnerPinAccountRepo{accounts: map[int64]*service.Account{
				63: {ID: 63, Platform: service.PlatformDeepseek, Status: service.StatusActive, Schedulable: true},
				64: {ID: 64, Platform: service.PlatformDeepseek, Status: service.StatusActive, Schedulable: !tt.paused},
			}}
			h := newFileOwnerMessagesHandler(t, cache, repo)
			c, rec, apiKey := newFileOwnerPinContext(t, tt.platform, requester, chatBody(tt.fileID))
			pin, rejected := h.resolveFileOwnerPin(c, apiKey, service.FileRefChat, []byte(chatBody(tt.fileID)))

			require.Equal(t, tt.wantReject, rejected, "body=%s", rec.Body.String())
			if tt.wantReject {
				require.Equal(t, tt.wantStatus, rec.Code)
				require.Contains(t, rec.Body.String(), tt.wantMessage)
				require.False(t, pin.Pinned)
				return
			}
			if tt.wantPinned == 0 {
				require.False(t, pin.Pinned)
				return
			}
			require.True(t, pin.Pinned)
			require.Equal(t, tt.wantPinned, pin.AccountID)
			ctxPin, ok := service.FileOwnerPinFromContext(c.Request.Context())
			require.True(t, ok)
			require.Equal(t, tt.wantPinned, ctxPin.AccountID)
		})
	}
}
