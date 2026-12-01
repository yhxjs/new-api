package model

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConsumeLogTokenTotalsIncludeSeparateCacheUsage(t *testing.T) {
	tests := []struct {
		name             string
		promptTokens     int
		completionTokens int
		other            map[string]any
		wantTokens       int
	}{
		{
			name:             "reported claude request counts the complete input",
			promptTokens:     5646,
			completionTokens: 50,
			other: map[string]any{
				"usage_semantic":           "anthropic",
				"cache_tokens":             171446,
				"cache_write_tokens":       76175,
				"cache_creation_tokens":    76175,
				"cache_creation_tokens_5m": 76175,
			},
			wantTokens: 253317,
		},
		{
			name:             "reported gpt request does not add included cache again",
			promptTokens:     150382,
			completionTokens: 253,
			other: map[string]any{
				"input_tokens_total": 150382,
				"cache_tokens":       142336,
				"cache_write_tokens": 0,
			},
			wantTokens: 150635,
		},
		{
			name:             "anthropic input excludes cache reads and writes",
			promptTokens:     100,
			completionTokens: 10,
			other: map[string]any{
				"usage_semantic":           "anthropic",
				"cache_tokens":             30,
				"cache_write_tokens":       50,
				"cache_creation_tokens":    50,
				"cache_creation_tokens_5m": 10,
				"cache_creation_tokens_1h": 20,
			},
			wantTokens: 190,
		},
		{
			name:             "explicit total input already includes cache",
			promptTokens:     100,
			completionTokens: 10,
			other: map[string]any{
				"usage_semantic":     "anthropic",
				"input_tokens_total": 180,
				"cache_tokens":       30,
				"cache_write_tokens": 50,
			},
			wantTokens: 190,
		},
		{
			name:             "openai input already includes cache",
			promptTokens:     180,
			completionTokens: 10,
			other: map[string]any{
				"cache_tokens":       30,
				"cache_write_tokens": 50,
			},
			wantTokens: 190,
		},
		{
			name:             "upstream claude format does not change openai input semantics",
			promptTokens:     180,
			completionTokens: 10,
			other: map[string]any{
				"claude":             true,
				"cache_tokens":       30,
				"cache_write_tokens": 50,
			},
			wantTokens: 190,
		},
		{
			name: "cache only anthropic usage contributes to totals",
			other: map[string]any{
				"usage_semantic":     "anthropic",
				"cache_tokens":       30,
				"cache_write_tokens": 50,
			},
			wantTokens: 80,
		},
		{
			name:             "negative cache metadata cannot reduce totals",
			promptTokens:     100,
			completionTokens: 10,
			other: map[string]any{
				"usage_semantic":     "anthropic",
				"cache_tokens":       -30,
				"cache_write_tokens": -50,
			},
			wantTokens: 110,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			truncateTables(t)
			previousExportEnabled := common.DataExportEnabled
			previousLogEnabled := common.LogConsumeEnabled
			common.DataExportEnabled = true
			common.LogConsumeEnabled = true
			CacheQuotaDataLock.Lock()
			previousCache := CacheQuotaData
			CacheQuotaData = make(map[string]*QuotaData)
			CacheQuotaDataLock.Unlock()
			t.Cleanup(func() {
				common.DataExportEnabled = previousExportEnabled
				common.LogConsumeEnabled = previousLogEnabled
				CacheQuotaDataLock.Lock()
				CacheQuotaData = previousCache
				CacheQuotaDataLock.Unlock()
			})
			require.NoError(t, DB.Create(&User{
				Id:       1,
				Username: "cache-user",
				Password: "unused-password-hash",
				Group:    "default",
				AffCode:  "cache-token-test",
			}).Error)
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Set("username", "cache-user")
			other := NewLogOther()
			other.MergePublic(tt.other)

			RecordConsumeLog(ctx, 1, RecordConsumeLogParams{
				PromptTokens:     tt.promptTokens,
				CompletionTokens: tt.completionTokens,
				ModelName:        "cache-model",
				Quota:            123,
				Group:            "default",
				Other:            other,
			})
			SaveQuotaDataCache()

			var log Log
			require.NoError(t, LOG_DB.Where("user_id = ?", 1).First(&log).Error)
			assert.Equal(t, tt.promptTokens, log.PromptTokens)
			assert.Equal(t, tt.completionTokens, log.CompletionTokens)
			assert.Equal(t, 123, log.Quota)
			quotaData, err := GetAllQuotaDates(0, common.GetTimestamp(), "")
			require.NoError(t, err)
			require.Len(t, quotaData, 1)
			assert.Equal(t, tt.wantTokens, quotaData[0].TokenUsed)
			userRankings, err := GetUserRankingTotals(0, 0, 20)
			require.NoError(t, err)
			assert.Equal(t, []UserRankingTotal{{UserID: 1, TotalTokens: int64(tt.wantTokens)}}, userRankings)
			modelRankings, err := GetRankingQuotaTotals(0, 0)
			require.NoError(t, err)
			assert.Equal(t, []RankingQuotaTotal{{ModelName: "cache-model", TotalTokens: int64(tt.wantTokens)}}, modelRankings)
		})
	}
}
