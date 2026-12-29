package handler

import (
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// fileOwnerPinState 是本次请求的文件归属硬钉结果；Pinned 时 selectionCtx 已带
// 上 service.WithFileOwnerPin，调度器只会选上传账号。
type fileOwnerPinState struct {
	Pinned    bool
	AccountID int64
	Platform  string
}

// resolveFileOwnerPin 解析请求体里的 file_id 并设置硬钉上下文。
//   - deepseek 分组：严格模式，未绑定/属于他人/分属多账号都直接拒绝；
//   - composite 分组：宽松模式，只有查到归属记录时才硬钉/拒绝，查不到时交回
//     原有调度（避免误伤其他平台的 file_id）。
//
// 返回 rejected=true 表示已经写出错误响应，调用方必须立即 return。
func (h *OpenAIGatewayHandler) resolveFileOwnerPin(c *gin.Context, apiKey *service.APIKey, protocol service.FileReferenceProtocol, body []byte) (fileOwnerPinState, bool) {
	if h == nil || h.gatewayService == nil {
		return fileOwnerPinState{}, false
	}
	return h.resolveFileOwnerPinIDs(c, apiKey, service.FileIDsForProtocol(body, protocol))
}

func (h *OpenAIGatewayHandler) resolveFileOwnerPinIDs(c *gin.Context, apiKey *service.APIKey, fileIDs []string) (fileOwnerPinState, bool) {
	if h == nil || h.gatewayService == nil || apiKey == nil || apiKey.Group == nil || len(fileIDs) == 0 {
		return fileOwnerPinState{}, false
	}
	platform := strings.TrimSpace(apiKey.Group.Platform)
	strict := platform == service.PlatformDeepseek
	if !strict && platform != service.PlatformComposite {
		return fileOwnerPinState{}, false
	}

	ownerID, ownerPlatform, decision, _ := h.gatewayService.ResolveFileOwner(c.Request.Context(), apiKey.UserID, fileIDs)
	switch decision {
	case service.AnthropicFileOwnerNone:
		return fileOwnerPinState{}, false
	case service.AnthropicFileOwnerPinned:
		if h.gatewayService.FileOwnerAccountUnavailable(c.Request.Context(), ownerID) {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", service.FileOwnerReuploadMessage)
			return fileOwnerPinState{}, true
		}
		c.Request = c.Request.WithContext(service.WithFileOwnerPin(c.Request.Context(), ownerID, ownerPlatform))
		return fileOwnerPinState{Pinned: true, AccountID: ownerID, Platform: ownerPlatform}, false
	case service.AnthropicFileOwnerForeign:
		h.errorResponse(c, http.StatusForbidden, "permission_error", service.FileOwnerForeignMessage)
		return fileOwnerPinState{}, true
	case service.AnthropicFileOwnerConflict:
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", service.FileOwnerConflictMessage)
		return fileOwnerPinState{}, true
	case service.AnthropicFileOwnerStoreError:
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", service.FileOwnerLookupUnavailableMessage)
		return fileOwnerPinState{}, true
	case service.AnthropicFileOwnerUnknown:
		if strict {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", service.FileOwnerNotBoundMessage)
			return fileOwnerPinState{}, true
		}
		return fileOwnerPinState{}, false
	}
	return fileOwnerPinState{}, false
}

// rejectPinnedFileOwnerUnavailable 在硬钉账号无法选中（停用、无余额、失败重选）
// 时向客户端输出“重传文件重新绑定”的提示，返回 true 表示已处理。
func (h *OpenAIGatewayHandler) rejectPinnedFileOwnerUnavailable(c *gin.Context, pin fileOwnerPinState, streamStarted bool) bool {
	if !pin.Pinned {
		return false
	}
	h.handleStreamingAwareError(c, http.StatusBadRequest, "invalid_request_error", service.FileOwnerReuploadMessage, streamStarted)
	return true
}
