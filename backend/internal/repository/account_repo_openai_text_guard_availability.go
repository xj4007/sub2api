package repository

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// CountOpenAITextGuardSchedulableAccounts 返回当前可调度（active、schedulable、非限流，
// 且模型映射支持该模型）的 OpenAI 账号数，用于首字守卫的“最低可用账号保护”。
// 通过 service 的 openAITextGuardSchedulableCounter 可选接口按类型断言调用，未改 AccountRepository。
func (r *accountRepository) CountOpenAITextGuardSchedulableAccounts(ctx context.Context, modelKey string) (int, error) {
	accounts, err := r.ListSchedulableByPlatforms(ctx, []string{service.PlatformOpenAI})
	if err != nil {
		return 0, err
	}
	count := 0
	for i := range accounts {
		account := &accounts[i]
		if !account.IsOpenAI() || !account.IsModelSupported(modelKey) {
			continue
		}
		if account.IsSchedulableForModelWithContext(ctx, modelKey) {
			count++
		}
	}
	return count, nil
}
