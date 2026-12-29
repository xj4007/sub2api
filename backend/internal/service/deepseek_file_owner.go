package service

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// defaultFileOwnerTTL 是 file_id → 上传账号归属的缓存有效期。上传路径由
// ensureDeepseekFileExpiry 统一注入 12 小时 expires_after，归属键按实际
// expires_at 设置；0 仅用于没有上传表单的旧调用/测试（Redis 不过期）。
const defaultFileOwnerTTL = time.Duration(0)

// anthropicFileOwnerTTL 保留给旧调用方/测试，等价于默认有效期。
const anthropicFileOwnerTTL = defaultFileOwnerTTL

// 文件归属相关的用户可见错误文案（Chat/Responses/Files 使用）。
const (
	// FileOwnerReuploadMessage：file_id 绑定的上游账号已不可用（停用/无余额），
	// 需要用户重新上传文件以重新绑定可用账号。
	FileOwnerReuploadMessage = "The upstream account bound to this file is unavailable (disabled or out of balance). Please re-upload the file to rebind it to an available account. 该文件绑定的上游账号已不可用（停用或余额不足），请重新上传文件以绑定可用账号后再试。"
	// FileOwnerNotBoundMessage：file_id 没有网关归属记录（旧文件/直连上游上传）。
	FileOwnerNotBoundMessage = "This file is not bound to this gateway. Please re-upload the file to bind it to an upstream account. 该文件尚未绑定到本网关，请重新上传文件后再使用。"
	// FileOwnerForeignMessage：file_id 属于其他用户。
	FileOwnerForeignMessage = "file_id belongs to another user"
	// FileOwnerConflictMessage：一次请求引用了分属不同账号的 file_id。
	FileOwnerConflictMessage = "file_ids resolve to different accounts; re-upload the files"
	// FileOwnerLookupUnavailableMessage：归属缓存读取失败（可重试）。
	FileOwnerLookupUnavailableMessage = "file owner lookup is temporarily unavailable"
)

// FileReferenceProtocol 是 file_id 引用所在的入站协议。
type FileReferenceProtocol string

const (
	FileRefAnthropic FileReferenceProtocol = "anthropic"
	FileRefChat      FileReferenceProtocol = "chat"
	FileRefResponses FileReferenceProtocol = "responses"
)

// fileOwnerPinContextKey 在请求上下文中携带“本次请求必须使用该文件上传账号”
// 的硬钉标记；仅由文件归属解析成功的 handler 设置。
type fileOwnerPinContextKey struct{}

// FileOwnerPin 是文件归属硬钉的目标账号与平台。
type FileOwnerPin struct {
	AccountID int64
	Platform  string
}

func WithFileOwnerPin(ctx context.Context, accountID int64, platform string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if accountID <= 0 || strings.TrimSpace(platform) == "" {
		return ctx
	}
	return context.WithValue(ctx, fileOwnerPinContextKey{}, FileOwnerPin{AccountID: accountID, Platform: strings.TrimSpace(platform)})
}

func FileOwnerPinFromContext(ctx context.Context) (FileOwnerPin, bool) {
	if ctx == nil {
		return FileOwnerPin{}, false
	}
	pin, ok := ctx.Value(fileOwnerPinContextKey{}).(FileOwnerPin)
	if !ok || pin.AccountID <= 0 || strings.TrimSpace(pin.Platform) == "" {
		return FileOwnerPin{}, false
	}
	return pin, true
}

// AnthropicFileOwnerDecision 是 Anthropic Messages 请求中 file 源归属的判定结果。
// 解析顺序保证拒绝优先：storeError > foreign > unknown > conflict > pinned > none。
type AnthropicFileOwnerDecision int

const (
	// AnthropicFileOwnerNone 表示请求体没有任何 file 源，走原选号路径。
	AnthropicFileOwnerNone AnthropicFileOwnerDecision = iota
	// AnthropicFileOwnerPinned 表示全部 file 源都命中、属于请求用户，且指向同一
	// 账号+平台，可硬钉回上传账号。
	AnthropicFileOwnerPinned
	// AnthropicFileOwnerForeign 表示任一 file 源已知属于其他用户，必须拒绝（403）。
	AnthropicFileOwnerForeign
	// AnthropicFileOwnerUnknown 表示存在未命中/旧格式/字段非法的 file 源，或无法
	// 识别请求用户（userID<=0），无法证明归属，必须拒绝并要求重新上传（400）。
	AnthropicFileOwnerUnknown
	// AnthropicFileOwnerConflict 表示 file 源都属于请求用户但指向不同账号，一个
	// 请求无法同时满足，必须拒绝（400）。
	AnthropicFileOwnerConflict
	// AnthropicFileOwnerStoreError 表示归属缓存读取失败，无法判定，返回可重试
	// 错误（503）。
	AnthropicFileOwnerStoreError
)

// AnthropicFileIDs 扫描 Anthropic Messages 请求体，按出现顺序返回去重后的
// file 源 file_id。支持两种位置：
//   - messages[].content[] 中 {"type":"image"|"document","source":{"type":"file","file_id":"..."}}
//   - messages[].content[].type=="tool_result" 的 .content[] 中同样形状的块
//
// base64 图片/文本源、普通工具调用都不会产生 file_id，故返回空切片。
func AnthropicFileIDs(body []byte) []string {
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return nil
	}
	var ids []string
	seen := make(map[string]struct{})

	appendBlock := func(block gjson.Result) {
		blockType := block.Get("type").String()
		if blockType != "image" && blockType != "document" {
			return
		}
		source := block.Get("source")
		if source.Get("type").String() != "file" {
			return
		}
		fileID := strings.TrimSpace(source.Get("file_id").String())
		if fileID == "" {
			return
		}
		if _, ok := seen[fileID]; ok {
			return
		}
		seen[fileID] = struct{}{}
		ids = append(ids, fileID)
	}

	messages.ForEach(func(_, message gjson.Result) bool {
		message.Get("content").ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").String() == "tool_result" {
				block.Get("content").ForEach(func(_, nested gjson.Result) bool {
					appendBlock(nested)
					return true
				})
				return true
			}
			appendBlock(block)
			return true
		})
		return true
	})
	return ids
}

// ChatFileIDs 扫描 Chat Completions 请求体，返回去重后的 file_id：
// messages[].content[] 中 {"type":"file","file_id":"..."}（兼容 file.file_id）。
func ChatFileIDs(body []byte) []string {
	return fileIDsFromChatBody(body)
}

// ResponsesFileIDs 扫描 Responses 请求体，返回去重后的 file_id：
// input[].content[] 与 function_call_output/custom_tool_call_output 的 output[]
// 中 {"type":"input_image"|"input_file","file_id":"..."}。
func ResponsesFileIDs(body []byte) []string {
	return fileIDsFromResponsesBody(body)
}

// FileIDsForProtocol 按入站协议扫描请求体中的 file_id（Anthropic / Chat /
// Responses），供文件归属硬钉使用。
func FileIDsForProtocol(body []byte, protocol FileReferenceProtocol) []string {
	switch protocol {
	case FileRefChat:
		return ChatFileIDs(body)
	case FileRefResponses:
		return ResponsesFileIDs(body)
	case FileRefAnthropic:
		return AnthropicFileIDs(body)
	default:
		return nil
	}
}

func appendUniqueFileID(ids *[]string, seen map[string]struct{}, raw string) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return
	}
	if _, ok := seen[id]; ok {
		return
	}
	seen[id] = struct{}{}
	*ids = append(*ids, id)
}

func fileIDsFromChatBody(body []byte) []string {
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return nil
	}
	var ids []string
	seen := make(map[string]struct{})
	messages.ForEach(func(_, message gjson.Result) bool {
		message.Get("content").ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").String() != "file" {
				return true
			}
			appendUniqueFileID(&ids, seen, block.Get("file_id").String())
			appendUniqueFileID(&ids, seen, block.Get("file.file_id").String())
			return true
		})
		return true
	})
	return ids
}

func fileIDsFromResponsesBody(body []byte) []string {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return nil
	}
	var ids []string
	seen := make(map[string]struct{})
	appendBlock := func(block gjson.Result) {
		switch block.Get("type").String() {
		case "input_image", "input_file":
			appendUniqueFileID(&ids, seen, block.Get("file_id").String())
		}
	}
	input.ForEach(func(_, item gjson.Result) bool {
		item.Get("content").ForEach(func(_, block gjson.Result) bool {
			appendBlock(block)
			return true
		})
		item.Get("output").ForEach(func(_, block gjson.Result) bool {
			appendBlock(block)
			return true
		})
		return true
	})
	return ids
}

// recordFileOwner 从 /v1/files 上传响应中提取 file_id 并记录归属（归属用户 +
// 上传账号）。OpenAI 形状（{"id":...}）与 Anthropic 形状（{"id":...,"type":"file"}）
// 都接受；解析或写入失败只记日志，不影响已经成功的上传响应。
func (s *OpenAIGatewayService) recordFileOwner(ctx context.Context, userID int64, account *Account, groupID *int64, respBody []byte, ttl time.Duration) {
	if len(respBody) == 0 {
		return
	}
	fileID := strings.TrimSpace(gjson.GetBytes(respBody, "id").String())
	if fileID == "" {
		return
	}
	if err := s.BindFileOwner(ctx, userID, account, fileID, ttl); err != nil {
		accountID := int64(0)
		if account != nil {
			accountID = account.ID
		}
		slog.Warn("anthropic_file_owner_bind_failed",
			"user_id", userID,
			"group_id", derefGroupID(groupID),
			"account_id", accountID,
			"error", err,
		)
	}
}

// BindFileOwner 记录 file_id 由用户 ownerUserID 在 account 上传。ownerUserID<=0
// 表示无法确定归属用户：直接返回 nil 且不写缓存，之后请求带该 file_id 时无法
// 证明归属，会被判定为 unknown 并要求重新上传（fail-closed）。上传响应写回
// 客户端前调用；调用方失败只记日志，不影响上传结果。
func (s *OpenAIGatewayService) BindFileOwner(ctx context.Context, ownerUserID int64, account *Account, fileID string, ttl time.Duration) error {
	if s == nil || s.cache == nil {
		return fmt.Errorf("file owner cache is unavailable")
	}
	if ownerUserID <= 0 {
		return nil
	}
	if account == nil || account.ID <= 0 {
		return fmt.Errorf("file owner account is invalid")
	}
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return fmt.Errorf("file id is empty")
	}
	if ttl < 0 {
		ttl = defaultFileOwnerTTL
	}
	return s.cache.SetAnthropicFileOwner(ctx, fileID, ownerUserID, account.ID, account.Platform, ttl)
}

// BindAnthropicFileOwner 兼容旧调用方：使用默认有效期记录归属。
func (s *OpenAIGatewayService) BindAnthropicFileOwner(ctx context.Context, ownerUserID int64, account *Account, fileID string) error {
	return s.BindFileOwner(ctx, ownerUserID, account, fileID, defaultFileOwnerTTL)
}

// DeleteFileOwner 在文件删除成功后清理归属记录，避免旧 file_id 被硬钉到已删除
// 文件对应的账号。
func (s *OpenAIGatewayService) DeleteFileOwner(ctx context.Context, fileID string) {
	fileID = strings.TrimSpace(fileID)
	if s == nil || s.cache == nil || fileID == "" {
		return
	}
	if err := s.cache.DeleteAnthropicFileOwner(ctx, fileID); err != nil {
		slog.Warn("file_owner_delete_failed", "file_id", fileID, "error", err)
	}
}

// ResolveAnthropicFileOwner 解析请求体里的 file 源并查缓存归属，返回明确判定：
//   - AnthropicFileOwnerNone：请求体没有 file 源，走原选号路径；
//   - AnthropicFileOwnerPinned：全部 file 源命中、属于 requesterUserID 且指向
//     同一账号+平台，可硬钉；
//   - AnthropicFileOwnerForeign：任一命中记录 ownerUserID != requesterUserID，
//     调用方必须 403；
//   - AnthropicFileOwnerUnknown：任一 file 源未命中/旧格式/字段非法，或
//     requesterUserID<=0，调用方必须 400 要求重新上传；
//   - AnthropicFileOwnerConflict：都属于 requesterUserID 但指向不同账号，
//     调用方必须 400；
//   - AnthropicFileOwnerStoreError：归属缓存读取失败（err 非 nil），调用方
//     应返回 503 可重试错误。
//
// 判定优先级固定为 storeError > foreign > unknown > conflict > pinned > none：
// 拒绝优先，且绝不把未知/读失败的 file 源当作通过后硬钉——否则自有已绑定
// file 与未知 file 混合时会把未授权文件一起转发。缓存读取错误按未知处理，
// 不阻断为"无归属"。
func (s *OpenAIGatewayService) ResolveAnthropicFileOwner(ctx context.Context, requesterUserID int64, body []byte) (ownerAccountID int64, platform string, decision AnthropicFileOwnerDecision, err error) {
	return s.ResolveFileOwner(ctx, requesterUserID, AnthropicFileIDs(body))
}

// ResolveFileOwner 按已解析出的 file_id 列表查缓存归属并给出判定。判定语义与
// ResolveAnthropicFileOwner 一致，供 Anthropic Messages / Chat Completions /
// Responses / Files GET/DELETE 共用。
func (s *OpenAIGatewayService) ResolveFileOwner(ctx context.Context, requesterUserID int64, fileIDs []string) (ownerAccountID int64, platform string, decision AnthropicFileOwnerDecision, err error) {
	if len(fileIDs) == 0 {
		return 0, "", AnthropicFileOwnerNone, nil
	}
	if s == nil || s.cache == nil {
		return 0, "", AnthropicFileOwnerStoreError, fmt.Errorf("anthropic file owner cache is unavailable")
	}
	if requesterUserID <= 0 {
		return 0, "", AnthropicFileOwnerUnknown, nil
	}
	ownerID := int64(0)
	ownerPlatform := ""
	hit := false
	conflict := false
	foreign := false
	unknown := false
	var storeErr error
	for _, fileID := range fileIDs {
		cachedUserID, accountID, cachedPlatform, found, err := s.cache.GetAnthropicFileOwner(ctx, fileID)
		if err != nil {
			slog.Warn("anthropic_file_owner_lookup_failed", "error", err)
			if storeErr == nil {
				storeErr = err
			}
			continue
		}
		if !found || cachedUserID <= 0 || accountID <= 0 || cachedPlatform == "" {
			unknown = true
			continue
		}
		if cachedUserID != requesterUserID {
			foreign = true
			continue
		}
		if !hit {
			ownerID, ownerPlatform, hit = accountID, cachedPlatform, true
			continue
		}
		if accountID != ownerID || cachedPlatform != ownerPlatform {
			conflict = true
		}
	}
	switch {
	case storeErr != nil:
		return 0, "", AnthropicFileOwnerStoreError, storeErr
	case foreign:
		return 0, "", AnthropicFileOwnerForeign, nil
	case unknown:
		return 0, "", AnthropicFileOwnerUnknown, nil
	case conflict:
		return 0, "", AnthropicFileOwnerConflict, nil
	case hit:
		return ownerID, ownerPlatform, AnthropicFileOwnerPinned, nil
	default:
		return 0, "", AnthropicFileOwnerUnknown, nil
	}
}

// SelectAnthropicFileOwnerAccount 只准入 file_id 的上传账号：复用 Grok video
// 的同款硬钉路径（PreserveStickyBinding + DisableStickyEscape），失败即
// ErrNoAvailableAccounts，绝不回退到组内其它上游（换号只会继续 400）。
func (s *OpenAIGatewayService) SelectFileOwnerAccount(
	ctx context.Context, groupID *int64, ownerID int64, platform, requestedModel string,
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	decision := OpenAIAccountScheduleDecision{Layer: openAIAccountScheduleLayerSessionSticky}
	platform = strings.TrimSpace(platform)
	if ownerID <= 0 || platform == "" {
		return nil, decision, ErrNoAvailableAccounts
	}
	// sessionHash 仅用于满足 selectBySessionHash 的非空校验；StickyAccountID 已
	// 给出且 PreserveStickyBinding=true，该键既不会被读取也不会被改写。
	sessionHash := "file-owner:" + NormalizeOpenAICompatiblePlatform(platform) + ":" + strconv.FormatInt(ownerID, 10)
	return s.SelectMediaVideoRequestAccount(ctx, groupID, sessionHash, ownerID, requestedModel, platform)
}

// SelectAnthropicFileOwnerAccount 兼容旧调用方。
func (s *OpenAIGatewayService) SelectAnthropicFileOwnerAccount(
	ctx context.Context, groupID *int64, ownerID int64, platform, requestedModel string,
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	return s.SelectFileOwnerAccount(ctx, groupID, ownerID, platform, requestedModel)
}

// FileOwnerAccountUnavailable 判断文件绑定的上游账号是否已不可用：
//   - 账号不存在、非 active 或不可调度；
//   - 账号响应过 402/429（extra 的 balance_low 标记）；
//   - 余额探测快照明确显示不可用（balance_available=false，且快照在 24h 内）。
//
// 只用于文件归属硬钉的失败提示，不改变普通调度语义。
func (s *OpenAIGatewayService) FileOwnerAccountUnavailable(ctx context.Context, accountID int64) bool {
	if s == nil || s.accountRepo == nil || accountID <= 0 {
		return true
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return true
	}
	if account.Status != StatusActive || !account.Schedulable {
		return true
	}
	return account.CNProviderBalanceUnavailable()
}

// deepseekFileOwnerExpiryGrace 是文件归属缓存相对上游 expires_at 的宽限，避免
// 临界秒客户端仍持有合法 file_id 时网关提前判未绑定。
const deepseekFileOwnerExpiryGrace = 10 * time.Minute

// DeepseekFileOwnerTTLForResponse 计算 file_id 归属缓存的有效期：
//   - 上传响应带 expires_at（OpenAI 形状）时，取到 expires_at 的剩余时间 +
//     宽限；
//   - 否则解析 multipart 请求的 expires_after[seconds] 并按该秒数 + 宽限；
//   - 都没有时返回 0（官方文件永久有效，归属键也不设过期）。
func DeepseekFileOwnerTTLForResponse(respBody []byte, contentType string, reqBody []byte) time.Duration {
	if expiresAt := gjson.GetBytes(respBody, "expires_at").Int(); expiresAt > 0 {
		ttl := time.Until(time.Unix(expiresAt, 0)) + deepseekFileOwnerExpiryGrace
		if ttl > 0 {
			return ttl
		}
		return 0
	}
	return DeepseekFileOwnerTTL(contentType, reqBody)
}

// DeepseekFileOwnerTTL 解析 multipart 上传里的 expires_after[seconds]；缺失或
// 非法时返回 0（永久，Redis 不设过期），与官方“不传则永久有效”对齐。
func DeepseekFileOwnerTTL(contentType string, body []byte) time.Duration {
	marker := []byte(`name="expires_after[seconds]"`)
	idx := bytes.Index(body, marker)
	if idx < 0 {
		return 0
	}
	rest := body[idx:]
	sep := bytes.Index(rest, []byte("\r\n\r\n"))
	if sep < 0 {
		return 0
	}
	value := rest[sep+4:]
	end := bytes.Index(value, []byte("\r\n"))
	if end < 0 {
		return 0
	}
	seconds, err := strconv.Atoi(strings.TrimSpace(string(value[:end])))
	if err != nil || seconds < 3600 || seconds > 2592000 {
		return 0
	}
	return time.Duration(seconds)*time.Second + deepseekFileOwnerExpiryGrace
}
