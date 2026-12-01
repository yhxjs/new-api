package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	channeladaptor "github.com/QuantumNous/new-api/relay/channel"
	openaichannel "github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/degradation_setting"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/tidwall/gjson"
)

type DegradationProbeResult struct {
	Status          int
	LatencyMs       int
	TokenCount      int
	ReasoningTokens int
	Detail          string
}

// presetReasoningHeadroom extends the completion budget for preset reasoning
// efforts: their thinking tokens share the completion limit, so without extra
// headroom the reasoning swallows the probe's entire visible output and every
// round reports a false mismatch. custom bindings carry their own budget.
var presetReasoningHeadroom = map[string]int{
	"low":    1024,
	"medium": 2048,
	"high":   4096,
}

type claudeProbeModelMeta struct {
	baseModel       string
	suffixEffort    string
	hasEffortSuffix bool
	adaptiveOnly    bool
	adaptiveCapable bool
	adaptiveActive  bool
}

func parseClaudeProbeModelMeta(modelName string, isClaude bool) claudeProbeModelMeta {
	if !isClaude {
		return claudeProbeModelMeta{baseModel: modelName}
	}
	claudeModelName := modelName
	if index := strings.Index(claudeModelName, "claude-"); index >= 0 {
		claudeModelName = claudeModelName[index:]
	}
	claudeModelName = strings.ReplaceAll(claudeModelName, ".", "-")
	adaptiveOnly := strings.HasPrefix(claudeModelName, "claude-opus-4-7") ||
		strings.HasPrefix(claudeModelName, "claude-opus-4-8")
	adaptiveCapable := adaptiveOnly || strings.HasPrefix(claudeModelName, "claude-opus-4-6")
	baseModel, suffixEffort, hasEffortSuffix := reasoning.TrimEffortSuffixWithSuffixes(modelName, reasoning.EffortSuffixes)
	return claudeProbeModelMeta{
		baseModel:       baseModel,
		suffixEffort:    suffixEffort,
		hasEffortSuffix: hasEffortSuffix,
		adaptiveOnly:    adaptiveOnly,
		adaptiveCapable: adaptiveCapable,
		adaptiveActive:  adaptiveOnly || (hasEffortSuffix && strings.HasPrefix(claudeModelName, "claude-opus-4-6")),
	}
}

func resolveProbeThinkingBudget(binding *degradation_setting.ModelProbeBinding) (int, error) {
	effort := binding.ReasoningEffort
	budget, preset := presetReasoningHeadroom[effort]
	if effort == "custom" {
		budget = binding.ThinkingBudget
	} else if !preset {
		return 0, fmt.Errorf("unsupported reasoning effort: %s", effort)
	}
	if budget <= 0 || budget > degradation_setting.MaxThinkingBudget {
		return 0, fmt.Errorf("thinking budget must be between 1 and %d", degradation_setting.MaxThinkingBudget)
	}
	return budget, nil
}

func validateClaudeThinkingBudget(modelName, effort string, budget int, adaptiveOnly bool) (int, error) {
	if adaptiveOnly && effort == "custom" {
		return 0, fmt.Errorf("model %s supports adaptive thinking instead of custom token budgets", modelName)
	}
	if effort == "low" {
		budget = 1280 // Matches the Claude converter's low preset.
	}
	if budget < 1024 {
		return 0, fmt.Errorf("Claude thinking budget must be at least 1024")
	}
	return budget, nil
}

func validateGeminiThinkingOff(rawModel, shortModel string) error {
	if strings.HasPrefix(shortModel, "gemini-2.5-pro") || strings.HasPrefix(shortModel, "gemini-3") ||
		(!strings.HasPrefix(shortModel, "gemini-2.5-flash") && strings.Contains(shortModel, "thinking")) {
		return fmt.Errorf("model %s cannot disable thinking", rawModel)
	}
	return nil
}

func validateGeminiThinkingTarget(shortModel, effort string, budget int) (useLevel bool, err error) {
	if strings.HasPrefix(shortModel, "gemini-3") {
		if effort == "custom" {
			return false, fmt.Errorf("Gemini 3 supports thinking levels instead of custom token budgets")
		}
		if strings.HasPrefix(shortModel, "gemini-3-pro") && effort == "medium" {
			return false, fmt.Errorf("Gemini 3 Pro supports low or high thinking levels")
		}
		return true, nil
	}
	minBudget := 1
	maxBudget := 24576
	if strings.HasPrefix(shortModel, "gemini-2.5-pro") {
		minBudget = 128
		maxBudget = 32768
	} else if strings.HasPrefix(shortModel, "gemini-2.5-flash-lite") {
		minBudget = 512
	}
	if budget < minBudget || budget > maxBudget {
		return false, fmt.Errorf("Gemini thinking budget must be between %d and %d", minBudget, maxBudget)
	}
	return false, nil
}

func applyClaudeProbeReasoningParams(req *dto.ClaudeRequest, binding *degradation_setting.ModelProbeBinding, maxTokens int) error {
	meta := parseClaudeProbeModelMeta(req.Model, true)
	if meta.adaptiveOnly {
		req.Temperature = nil
		req.TopP = nil
		req.TopK = nil
	}
	if binding == nil || binding.ReasoningEffort == "" {
		if meta.hasEffortSuffix && meta.suffixEffort != "" && meta.adaptiveCapable {
			req.Model = strings.TrimSuffix(meta.baseModel, "-thinking")
			outputConfig, err := common.Marshal(map[string]string{"effort": meta.suffixEffort})
			if err != nil {
				return err
			}
			req.Thinking = &dto.Thinking{Type: "adaptive"}
			if meta.adaptiveOnly {
				req.Thinking.Display = "summarized"
			}
			req.OutputConfig = outputConfig
			req.Temperature = nil
			req.TopP = nil
			req.TopK = nil
			if req.MaxTokens != nil {
				headroom := presetReasoningHeadroom[meta.suffixEffort]
				if headroom <= 0 {
					headroom = presetReasoningHeadroom["high"]
				}
				*req.MaxTokens = uint(maxTokens + headroom)
			}
		} else if model_setting.GetClaudeSettings().ThinkingAdapterEnabled && strings.HasSuffix(req.Model, "-thinking") {
			if !model_setting.ShouldPreserveThinkingSuffix(req.Model) {
				req.Model = strings.TrimSuffix(req.Model, "-thinking")
			}
			if meta.adaptiveOnly {
				req.Thinking = &dto.Thinking{Type: "adaptive", Display: "summarized"}
				req.OutputConfig = []byte(`{"effort":"high"}`)
				req.Temperature = nil
				req.TopP = nil
				req.TopK = nil
				if req.MaxTokens != nil {
					*req.MaxTokens = uint(maxTokens + presetReasoningHeadroom["high"])
				}
			} else {
				budget := presetReasoningHeadroom["medium"]
				req.Thinking = &dto.Thinking{
					Type:         "enabled",
					BudgetTokens: lo.ToPtr(budget),
				}
				req.Temperature = lo.ToPtr(1.0)
				if req.MaxTokens != nil {
					*req.MaxTokens = uint(maxTokens + budget)
				}
			}
		}
		return nil
	}
	effort := binding.ReasoningEffort
	if meta.adaptiveCapable {
		req.Model = strings.TrimSuffix(meta.baseModel, "-thinking")
	}
	if effort == "off" {
		req.Model = strings.TrimSuffix(meta.baseModel, "-thinking")
		req.Thinking = &dto.Thinking{Type: "disabled"}
		req.OutputConfig = nil
		req.Temperature = nil
		if req.MaxTokens != nil {
			*req.MaxTokens = uint(maxTokens)
		}
		return nil
	}
	budget, err := resolveProbeThinkingBudget(binding)
	if err != nil {
		return err
	}
	if meta.adaptiveActive && effort != "custom" {
		outputConfig, err := common.Marshal(map[string]string{"effort": effort})
		if err != nil {
			return err
		}
		req.Thinking = &dto.Thinking{Type: "adaptive"}
		if meta.adaptiveOnly {
			req.Thinking.Display = "summarized"
		}
		req.OutputConfig = outputConfig
		req.Temperature = nil
		req.TopP = nil
		req.TopK = nil
		if req.MaxTokens != nil {
			*req.MaxTokens = uint(maxTokens + budget)
		}
		return nil
	}
	budget, err = validateClaudeThinkingBudget(req.Model, effort, budget, meta.adaptiveOnly)
	if err != nil {
		return err
	}
	req.Thinking = &dto.Thinking{
		Type:         "enabled",
		BudgetTokens: lo.ToPtr(budget),
	}
	req.OutputConfig = nil
	req.Temperature = lo.ToPtr(1.0)
	if req.MaxTokens != nil {
		*req.MaxTokens = uint(maxTokens + budget)
	}
	return nil
}

func applyGeminiProbeReasoningParams(req *dto.GeminiChatRequest, modelName *string, binding *degradation_setting.ModelProbeBinding, maxTokens int) error {
	rawModel := ""
	if modelName != nil {
		rawModel = *modelName
	}
	shortModel := rawModel[strings.LastIndex(rawModel, "/")+1:]
	if binding == nil || binding.ReasoningEffort == "" {
		if !model_setting.GetGeminiSettings().ThinkingAdapterEnabled {
			return nil
		}
		if strings.Contains(shortModel, "-thinking-") {
			parts := strings.SplitN(rawModel, "-thinking-", 2)
			if len(parts) == 2 && parts[1] != "" {
				if budgetTokens, err := strconv.Atoi(parts[1]); err == nil && budgetTokens > 0 && budgetTokens <= degradation_setting.MaxThinkingBudget {
					if modelName != nil && !model_setting.ShouldPreserveThinkingSuffix(rawModel) {
						*modelName = parts[0]
					}
					req.GenerationConfig.ThinkingConfig = &dto.GeminiThinkingConfig{
						ThinkingBudget:  lo.ToPtr(budgetTokens),
						IncludeThoughts: lo.ToPtr(true),
					}
					req.GenerationConfig.Temperature = nil
					if req.GenerationConfig.MaxOutputTokens != nil {
						*req.GenerationConfig.MaxOutputTokens = uint(maxTokens + budgetTokens)
					}
				}
			}
		} else if strings.HasSuffix(shortModel, "-thinking") {
			if modelName != nil && !model_setting.ShouldPreserveThinkingSuffix(rawModel) {
				*modelName = strings.TrimSuffix(rawModel, "-thinking")
			}
			budget := presetReasoningHeadroom["medium"]
			req.GenerationConfig.ThinkingConfig = &dto.GeminiThinkingConfig{
				ThinkingBudget:  lo.ToPtr(budget),
				IncludeThoughts: lo.ToPtr(true),
			}
			req.GenerationConfig.Temperature = nil
			if req.GenerationConfig.MaxOutputTokens != nil {
				*req.GenerationConfig.MaxOutputTokens = uint(maxTokens + budget)
			}
		} else if strings.HasSuffix(shortModel, "-nothinking") {
			if modelName != nil && !model_setting.ShouldPreserveThinkingSuffix(rawModel) {
				*modelName = strings.TrimSuffix(rawModel, "-nothinking")
			}
			if !strings.HasPrefix(shortModel, "gemini-2.5-pro") && !strings.HasPrefix(shortModel, "gemini-3") {
				req.GenerationConfig.ThinkingConfig = &dto.GeminiThinkingConfig{
					ThinkingBudget: lo.ToPtr(0),
				}
				req.GenerationConfig.Temperature = nil
			}
		} else if baseModel, level, ok := reasoning.TrimEffortSuffixWithSuffixes(rawModel, reasoning.EffortSuffixes); ok && level != "" {
			if modelName != nil && !model_setting.ShouldPreserveThinkingSuffix(rawModel) {
				*modelName = baseModel
			}
			req.GenerationConfig.ThinkingConfig = &dto.GeminiThinkingConfig{
				IncludeThoughts: lo.ToPtr(true),
				ThinkingLevel:   level,
			}
			req.GenerationConfig.Temperature = nil
			if req.GenerationConfig.MaxOutputTokens != nil {
				headroom := presetReasoningHeadroom[level]
				if headroom <= 0 {
					headroom = presetReasoningHeadroom["high"]
				}
				*req.GenerationConfig.MaxOutputTokens = uint(maxTokens + headroom)
			}
		}
		return nil
	}
	effort := binding.ReasoningEffort
	if effort == "off" {
		if err := validateGeminiThinkingOff(rawModel, shortModel); err != nil {
			return err
		}
		if shortModel != "" && !strings.HasPrefix(shortModel, "gemini-2.5-flash") {
			req.GenerationConfig.Temperature = nil
			return nil
		}
		if modelName != nil {
			*modelName = strings.TrimSuffix(*modelName, "-nothinking")
		}
		req.GenerationConfig.ThinkingConfig = &dto.GeminiThinkingConfig{
			ThinkingBudget: lo.ToPtr(0),
		}
		req.GenerationConfig.Temperature = nil
		return nil
	}
	budget, err := resolveProbeThinkingBudget(binding)
	if err != nil {
		return err
	}
	if modelName != nil {
		*modelName = strings.TrimSuffix(*modelName, "-nothinking")
		rawModel = *modelName
		shortModel = rawModel[strings.LastIndex(rawModel, "/")+1:]
	}
	useLevel, err := validateGeminiThinkingTarget(shortModel, effort, budget)
	if err != nil {
		return err
	}
	if useLevel {
		req.GenerationConfig.ThinkingConfig = &dto.GeminiThinkingConfig{
			ThinkingLevel: effort,
		}
	} else {
		req.GenerationConfig.ThinkingConfig = &dto.GeminiThinkingConfig{
			ThinkingBudget: lo.ToPtr(budget),
		}
	}
	req.GenerationConfig.Temperature = nil
	if req.GenerationConfig.MaxOutputTokens != nil {
		*req.GenerationConfig.MaxOutputTokens = uint(maxTokens + budget)
	}
	return nil
}

// applyProbeReasoningParams reserves visible output in addition to the actual
// thinking budget and maps it to the provider's supported protocol fields.
func applyProbeReasoningParams(req *dto.GeneralOpenAIRequest, binding *degradation_setting.ModelProbeBinding, maxTokens, apiType int) error {
	isClaude := apiType == constant.APITypeAnthropic ||
		(apiType == constant.APITypeAws && strings.Contains(req.Model, "claude")) ||
		(apiType == constant.APITypeVertexAi && strings.HasPrefix(req.Model, "claude")) ||
		(apiType == constant.APITypeOpenRouter && strings.Contains(req.Model, "claude"))
	claudeMeta := parseClaudeProbeModelMeta(req.Model, isClaude)
	if claudeMeta.adaptiveOnly {
		// These models reject sampling fields even when thinking is inherited.
		req.Temperature = nil
		req.TopP = nil
		req.TopK = nil
	}
	if binding == nil {
		return nil
	}
	effort := binding.ReasoningEffort
	if effort == "" {
		return nil
	}
	if apiType == constant.APITypeDeepSeek {
		// Explicit probe settings take precedence over DeepSeek thinking aliases.
		req.Model, _, _, _ = reasoning.ParseDeepSeekV4ThinkingSuffix(req.Model)
	}
	isGemini := apiType == constant.APITypeGemini ||
		(apiType == constant.APITypeVertexAi && strings.HasPrefix(req.Model, "gemini"))
	if isClaude && claudeMeta.adaptiveCapable {
		// Explicit probe settings take precedence over adaptive model aliases.
		req.Model = strings.TrimSuffix(claudeMeta.baseModel, "-thinking")
	}
	if effort == "off" {
		modelName := req.Model[strings.LastIndex(req.Model, "/")+1:]
		if strings.HasPrefix(modelName, "gemini-2.5-pro") || strings.HasPrefix(modelName, "gemini-3") ||
			dto.IsOpenAIReasoningOModel(modelName) ||
			(dto.IsOpenAIGPT5Model(modelName) && (strings.Contains(modelName, "-pro") ||
				(!strings.HasPrefix(modelName, "gpt-5.") && !strings.HasPrefix(modelName, "gpt-5-chat")))) {
			return fmt.Errorf("model %s cannot disable thinking", req.Model)
		}
		switch {
		case isGemini:
			if err := validateGeminiThinkingOff(req.Model, modelName); err != nil {
				return err
			}
			if !strings.HasPrefix(modelName, "gemini-2.5-flash") {
				return nil // Earlier non-thinking models need no thinking_config.
			}
			// The converter skips extra_body for this suffix; use the base model
			// so an explicit zero survives even with suffix adaptation disabled.
			req.Model = strings.TrimSuffix(req.Model, "-nothinking")
			extraBody, err := common.Marshal(map[string]any{"google": map[string]any{"thinking_config": map[string]any{"thinking_budget": 0}}})
			if err != nil {
				return err
			}
			req.ExtraBody = extraBody
		case isClaude || apiType == constant.APITypeOpenRouter:
			encoded, err := common.Marshal(map[string]any{"enabled": false})
			if err != nil {
				return err
			}
			req.Reasoning = encoded
		case apiType == constant.APITypeDeepSeek || apiType == constant.APITypeOllama:
			req.ReasoningEffort = "none"
			req.MaxTokens = lo.ToPtr(uint(maxTokens))
			req.MaxCompletionTokens = nil
		case apiType == constant.APITypeOpenAI || apiType == constant.APITypeNewAPI:
			if strings.HasPrefix(modelName, "gpt-4") || strings.HasPrefix(modelName, "gpt-3.5") || strings.HasPrefix(modelName, "gpt-5-chat") {
				return nil
			}
			_, req.Model = reasoning.ParseOpenAIReasoningEffortFromModelSuffix(req.Model)
			req.ReasoningEffort = "none"
			encoded, err := common.Marshal(map[string]any{"effort": "none"})
			if err != nil {
				return err
			}
			req.Reasoning = encoded
			req.MaxTokens = nil
			req.MaxCompletionTokens = lo.ToPtr(uint(maxTokens))
		default:
			return fmt.Errorf("reasoning off is not supported by this provider")
		}
		req.Temperature = nil
		return nil
	}
	budget, err := resolveProbeThinkingBudget(binding)
	if err != nil {
		return err
	}
	if claudeMeta.adaptiveOnly && effort == "custom" {
		return fmt.Errorf("model %s supports adaptive thinking instead of custom token budgets", req.Model)
	}
	switch {
	case isClaude && apiType != constant.APITypeOpenRouter:
		if claudeMeta.adaptiveActive && effort != "custom" {
			encoded, err := common.Marshal(map[string]any{"effort": effort})
			if err != nil {
				return err
			}
			req.Reasoning = encoded
			req.Temperature = nil
			req.TopP = nil
			req.TopK = nil
			req.MaxTokens = lo.ToPtr(uint(maxTokens + budget))
			req.MaxCompletionTokens = nil
			return nil
		}
		budget, err = validateClaudeThinkingBudget(req.Model, effort, budget, claudeMeta.adaptiveOnly)
		if err != nil {
			return err
		}
		reasoning, err := common.Marshal(map[string]any{"max_tokens": budget})
		if err != nil {
			return err
		}
		req.Reasoning = reasoning
		req.Temperature = lo.ToPtr(1.0)
	case isGemini:
		req.Model = strings.TrimSuffix(req.Model, "-nothinking")
		shortModel := req.Model[strings.LastIndex(req.Model, "/")+1:]
		useLevel, err := validateGeminiThinkingTarget(shortModel, effort, budget)
		if err != nil {
			return err
		}
		thinking := map[string]any{"thinking_budget": budget, "include_thoughts": true}
		if useLevel {
			thinking = map[string]any{"thinking_level": effort, "include_thoughts": true}
		}
		extraBody, err := common.Marshal(map[string]any{"google": map[string]any{"thinking_config": thinking}})
		if err != nil {
			return err
		}
		req.ExtraBody = extraBody
		req.Temperature = nil
	case apiType == constant.APITypeOpenRouter:
		reasoning := map[string]any{"enabled": true, "effort": effort}
		if effort == "custom" {
			reasoning = map[string]any{"enabled": true, "max_tokens": budget}
		}
		encoded, err := common.Marshal(reasoning)
		if err != nil {
			return err
		}
		req.Reasoning = encoded
		req.Temperature = nil
	default:
		if effort == "custom" {
			return fmt.Errorf("custom thinking budget is not supported by this provider")
		}
		// The OpenAI adaptor derives effort from known reasoning-model suffixes.
		// Remove that suffix so the explicit probe binding keeps precedence.
		if dto.IsOpenAIReasoningOModel(req.Model) || dto.IsOpenAIGPT5Model(req.Model) {
			_, req.Model = reasoning.ParseOpenAIReasoningEffortFromModelSuffix(req.Model)
		}
		req.ReasoningEffort = effort
		reasoningData, err := common.Marshal(map[string]any{"effort": effort})
		if err != nil {
			return err
		}
		req.Reasoning = reasoningData
		req.Temperature = nil
		if apiType == constant.APITypeDeepSeek {
			req.MaxTokens = lo.ToPtr(uint(maxTokens + budget))
			req.MaxCompletionTokens = nil
		} else {
			req.MaxTokens = nil
			req.MaxCompletionTokens = lo.ToPtr(uint(maxTokens + budget))
		}
		return nil
	}
	req.MaxTokens = lo.ToPtr(uint(maxTokens + budget))
	req.MaxCompletionTokens = nil
	return nil
}

// probeMatchWindowRunes caps the content fed to keyword/regex matching. Go's
// regexp (RE2) runs in linear time, but its cost still scales with input
// length and there is no per-match deadline, so an expensive admin pattern
// over unbounded output would burn CPU every round; probe outputs are short
// by design (max_tokens is capped), so the tail beyond this window cannot be
// a meaningful match target anyway.
const probeMatchWindowRunes = 4096

func ExecuteDegradationProbe(
	ctx context.Context,
	probeUserID int,
	channel *model.Channel,
	modelName string,
	probe degradation_setting.ProbeConfig,
	binding *degradation_setting.ModelProbeBinding,
) *DegradationProbeResult {
	if ctx == nil {
		ctx = context.Background()
	}
	startTime := time.Now()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	rawProtocol := ""
	if binding != nil {
		rawProtocol = binding.Protocol
	}
	protocol := degradation_setting.NormalizeProtocol(rawProtocol)

	requestPath := "/v1/chat/completions"
	switch protocol {
	case degradation_setting.ProtocolAnthropic:
		requestPath = "/v1/messages"
	case degradation_setting.ProtocolGemini:
		requestPath = "/v1beta/models/gemini:generateContent"
	}

	c.Request = httptest.NewRequestWithContext(ctx, "POST", requestPath, bytes.NewBuffer([]byte("{}")))
	if protocol == degradation_setting.ProtocolGemini {
		c.Request.URL.Path = fmt.Sprintf("/v1beta/models/%s:generateContent", modelName)
	}
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("channel", channel.Type)
	c.Set("base_url", channel.GetBaseURL())
	// 与渠道测试一致地写入用户缓存：HandleGroupRatio 需要 user_group 才能应用
	// 用户分组专属比例，ModelPriceHelper 依赖 UserSetting.AcceptUnsetRatioModel，
	// RecordConsumeLog 依赖 username 键；缺失时未配倍率模型会误报 error。
	cache, cacheErr := model.GetUserCache(probeUserID)
	if cacheErr != nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: int(time.Since(startTime).Milliseconds()),
			Detail:    truncateDetail("load probe user cache failed: " + cacheErr.Error()),
		}
	}
	cache.WriteContext(c)
	c.Set("id", probeUserID)
	group, _ := model.GetUserGroup(probeUserID, false)
	c.Set("group", group)

	if setupErr := middleware.SetupContextForSelectedChannel(c, channel, modelName); setupErr != nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: int(time.Since(startTime).Milliseconds()),
			Detail:    truncateDetail(setupErr.Error()),
		}
	}

	maxTokens := probe.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 256
	}
	if maxTokens > degradation_setting.MaxProbeMaxTokens {
		maxTokens = degradation_setting.MaxProbeMaxTokens
	}

	temp := 0.0
	if probe.Temperature != nil {
		temp = *probe.Temperature
	}

	apiType, _ := common.ChannelType2APIType(channel.Type)
	var request dto.Request
	var relayFormat types.RelayFormat
	var err error

	switch protocol {
	case degradation_setting.ProtocolAnthropic:
		relayFormat = types.RelayFormatClaude
		claudeReq := &dto.ClaudeRequest{
			Model:       modelName,
			Stream:      lo.ToPtr(false),
			MaxTokens:   lo.ToPtr(uint(maxTokens)),
			Temperature: lo.ToPtr(temp),
			Messages: []dto.ClaudeMessage{
				{
					Role:    "user",
					Content: probe.Prompt,
				},
			},
		}
		if strings.TrimSpace(probe.SystemPrompt) != "" {
			claudeReq.System = probe.SystemPrompt
		}
		request = claudeReq

	case degradation_setting.ProtocolGemini:
		relayFormat = types.RelayFormatGemini
		geminiReq := &dto.GeminiChatRequest{
			Contents: []dto.GeminiChatContent{
				{
					Role:  "user",
					Parts: []dto.GeminiPart{{Text: probe.Prompt}},
				},
			},
			GenerationConfig: dto.GeminiChatGenerationConfig{
				MaxOutputTokens: lo.ToPtr(uint(maxTokens)),
				Temperature:     lo.ToPtr(temp),
			},
		}
		if strings.TrimSpace(probe.SystemPrompt) != "" {
			geminiReq.SystemInstructions = &dto.GeminiChatContent{
				Parts: []dto.GeminiPart{{Text: probe.SystemPrompt}},
			}
		}
		request = geminiReq

	default: // ProtocolOpenAI 或未指定 (ProtocolDefault)
		relayFormat = types.RelayFormatOpenAI
		var messages []dto.Message
		if strings.TrimSpace(probe.SystemPrompt) != "" {
			messages = append(messages, dto.Message{
				Role:    "system",
				Content: probe.SystemPrompt,
			})
		}
		messages = append(messages, dto.Message{
			Role:    "user",
			Content: probe.Prompt,
		})
		req := &dto.GeneralOpenAIRequest{
			Model:       modelName,
			Stream:      lo.ToPtr(false),
			Messages:    messages,
			MaxTokens:   lo.ToPtr(uint(maxTokens)),
			Temperature: lo.ToPtr(temp),
		}
		request = req
	}

	info, err := relaycommon.GenRelayInfo(c, relayFormat, request, nil)
	if err != nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: int(time.Since(startTime).Milliseconds()),
			Detail:    truncateDetail("gen relay info failed: " + err.Error()),
		}
	}

	info.IsChannelTest = true
	info.DisablePing = true
	info.InitChannelMeta(c)

	if err = helper.ModelMappedHelper(c, info, request); err != nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: int(time.Since(startTime).Milliseconds()),
			Detail:    truncateDetail("model mapped failed: " + err.Error()),
		}
	}
	request.SetModelName(info.UpstreamModelName)
	switch r := request.(type) {
	case *dto.GeneralOpenAIRequest:
		if err = applyProbeReasoningParams(r, binding, maxTokens, apiType); err != nil {
			return &DegradationProbeResult{
				Status:    model.DegradationStatusError,
				LatencyMs: int(time.Since(startTime).Milliseconds()),
				Detail:    truncateDetail("invalid reasoning configuration: " + err.Error()),
			}
		}
		info.UpstreamModelName = r.Model
	case *dto.ClaudeRequest:
		if err = applyClaudeProbeReasoningParams(r, binding, maxTokens); err != nil {
			return &DegradationProbeResult{
				Status:    model.DegradationStatusError,
				LatencyMs: int(time.Since(startTime).Milliseconds()),
				Detail:    truncateDetail("invalid reasoning configuration: " + err.Error()),
			}
		}
		info.UpstreamModelName = r.Model
	case *dto.GeminiChatRequest:
		if err = applyGeminiProbeReasoningParams(r, &info.UpstreamModelName, binding, maxTokens); err != nil {
			return &DegradationProbeResult{
				Status:    model.DegradationStatusError,
				LatencyMs: int(time.Since(startTime).Milliseconds()),
				Detail:    truncateDetail("invalid reasoning configuration: " + err.Error()),
			}
		}
	}
	if protocol == degradation_setting.ProtocolGemini {
		c.Request.URL.Path = fmt.Sprintf("/v1beta/models/%s:generateContent", info.UpstreamModelName)
		info.RequestURLPath = c.Request.URL.Path
	}
	if binding != nil {
		info.SetReasoningEffort(binding.ReasoningEffort)
	}

	useResponses := false
	if protocol == "" || protocol == degradation_setting.ProtocolOpenAI {
		if req, ok := request.(*dto.GeneralOpenAIRequest); ok {
			globalSettings := model_setting.GetGlobalSettings()
			if channel.Type == constant.ChannelTypeCodex || strings.Contains(strings.ToLower(req.Model), "codex") ||
				(!globalSettings.PassThroughRequestEnabled && !info.ChannelSetting.PassThroughBodyEnabled &&
					service.ShouldChatCompletionsUseResponsesGlobal(channel.Id, channel.Type, info.OriginModelName)) {
				useResponses = true
				if dto.IsOpenAIReasoningOModel(req.Model) || dto.IsOpenAIGPT5Model(req.Model) {
					req.Temperature = nil
				}
				responsesReq, convertErr := relayconvert.ChatCompletionsRequestToResponsesRequest(req)
				if convertErr != nil {
					return &DegradationProbeResult{
						Status:    model.DegradationStatusError,
						LatencyMs: int(time.Since(startTime).Milliseconds()),
						Detail:    truncateDetail("convert responses request failed: " + convertErr.Error()),
					}
				}
				responsesReq.Stream = lo.ToPtr(shouldUseStreamForAutomaticChannelTest(channel))
				request = responsesReq
				info.IsStream = *responsesReq.Stream
				info.RelayMode = relayconstant.RelayModeResponses
				info.RequestURLPath = "/v1/responses"
				c.Request.URL.Path = "/v1/responses"
			}
		}
	}
	if err = attachTestBillingRequestInput(info, request); err != nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: int(time.Since(startTime).Milliseconds()),
			Detail:    truncateDetail("marshal request failed: " + err.Error()),
		}
	}

	priceData, err := helper.ModelPriceHelper(c, info, 0, request.GetTokenCountMeta())
	if err != nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: int(time.Since(startTime).Milliseconds()),
			Detail:    truncateDetail("model price failed: " + err.Error()),
		}
	}

	adaptor := relay.GetAdaptor(apiType)
	if adaptor == nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: int(time.Since(startTime).Milliseconds()),
			Detail:    truncateDetail(fmt.Sprintf("adaptor is nil for api type: %d", apiType)),
		}
	}
	adaptor.Init(info)

	convertedRequest, err := convertDegradationProbeRequest(c, info, adaptor, request, binding)
	if err != nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: int(time.Since(startTime).Milliseconds()),
			Detail:    truncateDetail("convert request failed: " + err.Error()),
		}
	}

	convertedReqBytes, err := common.Marshal(convertedRequest)
	if err != nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: int(time.Since(startTime).Milliseconds()),
			Detail:    truncateDetail("marshal converted request failed: " + err.Error()),
		}
	}

	if relayFormat == types.RelayFormatClaude {
		convertedReqBytes, err = relaycommon.RemoveDisabledFields(convertedReqBytes, info.ChannelOtherSettings, info.ChannelSetting.PassThroughBodyEnabled)
		if err != nil {
			return &DegradationProbeResult{
				Status:    model.DegradationStatusError,
				LatencyMs: int(time.Since(startTime).Milliseconds()),
				Detail:    truncateDetail("remove disabled fields failed: " + err.Error()),
			}
		}
	}

	if len(info.ParamOverride) > 0 {
		convertedReqBytes, err = relaycommon.ApplyParamOverrideWithRelayInfo(convertedReqBytes, info)
		if err != nil {
			return &DegradationProbeResult{
				Status:    model.DegradationStatusError,
				LatencyMs: int(time.Since(startTime).Milliseconds()),
				Detail:    truncateDetail("param override failed: " + err.Error()),
			}
		}
	}

	requestBody := bytes.NewBuffer(convertedReqBytes)
	c.Request.Body = io.NopCloser(bytes.NewBuffer(convertedReqBytes))
	rawResp, err := adaptor.DoRequest(c, info, requestBody)
	latency := int(time.Since(startTime).Milliseconds())
	if err != nil {
		status := model.DegradationStatusError
		var netErr net.Error
		if ctx.Err() == context.DeadlineExceeded ||
			errors.Is(err, context.DeadlineExceeded) ||
			(errors.As(err, &netErr) && netErr.Timeout()) {
			status = model.DegradationStatusTimeout
		}
		return &DegradationProbeResult{
			Status:    status,
			LatencyMs: latency,
			Detail:    truncateDetail(err.Error()),
		}
	}

	var httpResp *http.Response
	if rawResp != nil {
		if hr, ok := rawResp.(*http.Response); ok {
			httpResp = hr
		}
	}

	isAwsSDKRequest := apiType == constant.APITypeAws && info.ChannelOtherSettings.AwsKeyType != dto.AwsKeyTypeApiKey
	if httpResp == nil && !isAwsSDKRequest {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: latency,
			Detail:    "upstream response is nil",
		}
	}

	if httpResp != nil {
		defer func() {
			if httpResp.Body != nil {
				_ = httpResp.Body.Close()
			}
		}()

		if httpResp.StatusCode != http.StatusOK {
			relayErr := service.RelayErrorHandler(c.Request.Context(), httpResp, true)
			detail := fmt.Sprintf("HTTP %d", httpResp.StatusCode)
			if relayErr != nil {
				detail = fmt.Sprintf("HTTP %d: %v", httpResp.StatusCode, relayErr)
			}
			status := model.DegradationStatusError
			if ctx.Err() == context.DeadlineExceeded {
				status = model.DegradationStatusTimeout
			}
			return &DegradationProbeResult{
				Status:    status,
				LatencyMs: int(time.Since(startTime).Milliseconds()),
				Detail:    truncateDetail(detail),
			}
		}
	}

	var usageAny any
	var respErr *types.NewAPIError
	if useResponses {
		if strings.Contains(strings.ToLower(httpResp.Header.Get("Content-Type")), "text/event-stream") {
			usageAny, respErr = openaichannel.OaiResponsesToChatBufferedStreamHandler(c, info, httpResp)
		} else {
			usageAny, respErr = openaichannel.OaiResponsesToChatHandler(c, info, httpResp)
		}
	} else {
		usageAny, respErr = adaptor.DoResponse(c, httpResp, info)
	}
	latency = int(time.Since(startTime).Milliseconds())
	if respErr != nil {
		status := model.DegradationStatusError
		if ctx.Err() == context.DeadlineExceeded {
			status = model.DegradationStatusTimeout
		}
		return &DegradationProbeResult{
			Status:    status,
			LatencyMs: latency,
			Detail:    truncateDetail(respErr.Error()),
		}
	}

	usage, usageErr := coerceTestUsage(usageAny, info.IsStream, info.GetEstimatePromptTokens())
	if usageErr != nil {
		return &DegradationProbeResult{
			Status:    model.DegradationStatusError,
			LatencyMs: latency,
			Detail:    truncateDetail("invalid usage: " + usageErr.Error()),
		}
	}

	// 与渠道测试一致：计算应计费用并写入消费日志供审计，但不扣减用户余额。
	quota, tieredResult := settleTestQuota(info, priceData, usage)
	other := buildTestLogOther(c, info, priceData, usage, tieredResult)
	model.RecordConsumeLog(c, probeUserID, model.RecordConsumeLogParams{
		ChannelId:        channel.Id,
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		ModelName:        info.OriginModelName,
		TokenName:        "模型巡检",
		Quota:            quota,
		Content:          []*common.Message{common.NewMessage("模型巡检")},
		UseTimeSeconds:   latency / 1000,
		IsStream:         info.IsStream,
		Group:            info.UsingGroup,
		Other:            other,
	})

	respBytes := w.Body.Bytes()
	return evaluateProbeOutput(respBytes, probe, latency, usage)
}

func convertDegradationProbeRequest(c *gin.Context, info *relaycommon.RelayInfo, adaptor channeladaptor.Adaptor, request dto.Request, binding *degradation_setting.ModelProbeBinding) (any, error) {
	if binding != nil && binding.ReasoningEffort != "" {
		// The explicit probe configuration already normalized the outbound model.
		// Do not let the original model suffix override it during conversion;
		// restore the original name for pricing, logging and probe results.
		originModel := info.OriginModelName
		info.OriginModelName = info.UpstreamModelName
		defer func() { info.OriginModelName = originModel }()
	} else if _, ok := request.(*dto.GeneralOpenAIRequest); ok {
		if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
			return nil, err
		}
	}
	switch req := request.(type) {
	case *dto.GeneralOpenAIRequest:
		return adaptor.ConvertOpenAIRequest(c, info, req)
	case *dto.OpenAIResponsesRequest:
		return adaptor.ConvertOpenAIResponsesRequest(c, info, *req)
	case *dto.ClaudeRequest:
		return adaptor.ConvertClaudeRequest(c, info, req)
	case *dto.GeminiChatRequest:
		return adaptor.ConvertGeminiRequest(c, info, req)
	default:
		return nil, fmt.Errorf("unsupported request type: %T", request)
	}
}

func evaluateProbeOutput(respBody []byte, probe degradation_setting.ProbeConfig, latencyMs int, usages ...*dto.Usage) *DegradationProbeResult {
	root := gjson.ParseBytes(respBody)

	content := root.Get("choices.0.message.content").String()
	if content == "" {
		content = root.Get("choices.0.text").String()
	}
	if content == "" && root.Get("content").IsArray() {
		var sb strings.Builder
		root.Get("content").ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").String() == "text" {
				sb.WriteString(block.Get("text").String())
			}
			return true
		})
		content = sb.String()
	}
	if content == "" && root.Get("candidates.0.content.parts").IsArray() {
		var sb strings.Builder
		root.Get("candidates.0.content.parts").ForEach(func(_, part gjson.Result) bool {
			if part.Get("thought").Bool() {
				return true
			}
			if t := part.Get("text").String(); t != "" {
				sb.WriteString(t)
			}
			return true
		})
		content = sb.String()
	}

	var usage *dto.Usage
	if len(usages) > 0 {
		usage = usages[0]
	}

	tokenCount := int(root.Get("usage.completion_tokens").Int())
	if tokenCount == 0 {
		tokenCount = int(root.Get("usage.output_tokens").Int())
	}
	if tokenCount == 0 {
		tokenCount = int(root.Get("usageMetadata.candidatesTokenCount").Int())
	}
	if tokenCount == 0 && usage != nil {
		tokenCount = usage.CompletionTokens
	}
	reasoningTokens := int(root.Get("usage.completion_tokens_details.reasoning_tokens").Int())
	if reasoningTokens == 0 {
		reasoningTokens = int(root.Get("usage.completion_token_details.reasoning_tokens").Int())
	}
	if reasoningTokens == 0 {
		reasoningTokens = int(root.Get("usage.reasoning_tokens").Int())
	}
	if reasoningTokens == 0 {
		reasoningTokens = int(root.Get("usage.thinking_tokens").Int())
	}
	if reasoningTokens == 0 {
		reasoningTokens = int(root.Get("usageMetadata.thoughtsTokenCount").Int())
	}
	if reasoningTokens == 0 && usage != nil {
		reasoningTokens = usage.CompletionTokenDetails.ReasoningTokens
	}

	contentTrimmed := strings.TrimSpace(content)
	if contentTrimmed == "" {
		if errMsg := root.Get("error.message").String(); errMsg != "" {
			return &DegradationProbeResult{
				Status:    model.DegradationStatusError,
				LatencyMs: latencyMs,
				Detail:    truncateDetail(errMsg),
			}
		}
		if errMsg := root.Get("error").String(); errMsg != "" {
			return &DegradationProbeResult{
				Status:    model.DegradationStatusError,
				LatencyMs: latencyMs,
				Detail:    truncateDetail(errMsg),
			}
		}
		if msg := root.Get("message").String(); msg != "" {
			return &DegradationProbeResult{
				Status:    model.DegradationStatusError,
				LatencyMs: latencyMs,
				Detail:    truncateDetail(msg),
			}
		}
		return &DegradationProbeResult{
			Status:          model.DegradationStatusMismatched,
			LatencyMs:       latencyMs,
			TokenCount:      tokenCount,
			ReasoningTokens: reasoningTokens,
			Detail:          truncateDetail("empty response content"),
		}
	}

	matchContent := contentTrimmed
	if runes := []rune(matchContent); len(runes) > probeMatchWindowRunes {
		matchContent = string(runes[:probeMatchWindowRunes])
	}
	evalContent := matchContent
	if !probe.CaseSensitive {
		evalContent = strings.ToLower(evalContent)
	}

	for _, exclude := range probe.ExcludeWords {
		ex := strings.TrimSpace(exclude)
		if ex == "" {
			continue
		}
		if !probe.CaseSensitive {
			ex = strings.ToLower(ex)
		}
		if strings.Contains(evalContent, ex) {
			return &DegradationProbeResult{
				Status:          model.DegradationStatusMismatched,
				LatencyMs:       latencyMs,
				TokenCount:      tokenCount,
				ReasoningTokens: reasoningTokens,
				Detail:          truncateDetail(fmt.Sprintf("hit exclude word [%s]: %s", exclude, contentTrimmed)),
			}
		}
	}

	matched := false
	switch probe.MatchRule {
	case "all":
		allHit := true
		compared := 0
		for _, kw := range probe.Keywords {
			target := strings.TrimSpace(kw)
			if target == "" {
				continue
			}
			compared++
			if !probe.CaseSensitive {
				target = strings.ToLower(target)
			}
			if !strings.Contains(evalContent, target) {
				allHit = false
				break
			}
		}
		// compared==0（关键词全为空白）时视为未命中，而不是无条件通过；
		// 正常配置已在保存校验时拦截，这里保持匹配器语义自洽。
		matched = compared > 0 && allHit
	case "regex":
		var compileErr error
		for _, pattern := range probe.Keywords {
			if strings.TrimSpace(pattern) == "" {
				continue
			}
			expr := pattern
			if !probe.CaseSensitive {
				expr = "(?i)" + expr
			}
			re, err := regexp.Compile(expr)
			if err != nil {
				compileErr = err
				continue
			}
			if re.MatchString(matchContent) {
				matched = true
				break
			}
		}
		if !matched && compileErr != nil {
			return &DegradationProbeResult{
				Status:          model.DegradationStatusError,
				LatencyMs:       latencyMs,
				TokenCount:      tokenCount,
				ReasoningTokens: reasoningTokens,
				Detail:          truncateDetail(fmt.Sprintf("invalid regex keyword: %v", compileErr)),
			}
		}
	default: // "any"
		for _, kw := range probe.Keywords {
			target := strings.TrimSpace(kw)
			if target == "" {
				continue
			}
			if !probe.CaseSensitive {
				target = strings.ToLower(target)
			}
			if strings.Contains(evalContent, target) {
				matched = true
				break
			}
		}
	}

	if !matched {
		return &DegradationProbeResult{
			Status:          model.DegradationStatusMismatched,
			LatencyMs:       latencyMs,
			TokenCount:      tokenCount,
			ReasoningTokens: reasoningTokens,
			Detail:          truncateDetail(contentTrimmed),
		}
	}

	return &DegradationProbeResult{
		Status:          model.DegradationStatusPassed,
		LatencyMs:       latencyMs,
		TokenCount:      tokenCount,
		ReasoningTokens: reasoningTokens,
		Detail:          "",
	}
}

func truncateDetail(s string) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= 500 {
		return s
	}
	return string(runes[:500]) + "..."
}
