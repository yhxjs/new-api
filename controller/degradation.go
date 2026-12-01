package controller

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/degradation_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type DegradationOverviewStats struct {
	PassRate        float64 `json:"pass_rate"`
	TotalExecutions int     `json:"total_executions"`
	MismatchCount   int     `json:"mismatch_count"`
	ErrorCount      int     `json:"error_count"`
	ActiveTargets   int     `json:"active_targets"`
	NextRunSeconds  int     `json:"next_run_seconds"`
	Enabled         bool    `json:"enabled"`
	// AggregationError marks a partial overview: the underlying log queries
	// failed, so the zeroed/empty figures must not be read as "all healthy".
	AggregationError bool `json:"aggregation_error"`
}

const DegradationTimelineSlots = 60

type DegradationSlotItem struct {
	ID              int64  `json:"id,omitempty"`
	Time            string `json:"time,omitempty"`
	Status          int    `json:"status"` // 1=通过, 2=答案不符, 3=错误, 4=超时, 0=无数据
	LatencyMs       int    `json:"latency_ms,omitempty"`
	TokenCount      int    `json:"token_count,omitempty"`
	ReasoningTokens int    `json:"reasoning_tokens,omitempty"` // 仅管理员可见
	Detail          string `json:"detail,omitempty"`
}

type DegradationProbeTimeline struct {
	ProbeID         string                `json:"probe_id"`
	ProbeName       string                `json:"probe_name"`
	PassRate        float64               `json:"pass_rate"`
	TotalExecutions int64                 `json:"total_executions"`
	Slots           []DegradationSlotItem `json:"slots"` // 近 60 次执行记录: 1=通过, 2=答案不符, 3=错误, 4=超时, 0=无数据
}

type DegradationSnapshotItem struct {
	Time            string `json:"time"`
	Status          int    `json:"status"`
	ProbeName       string `json:"probe_name"`
	LatencyMs       int    `json:"latency_ms"`
	TokenCount      int    `json:"token_count"`
	ReasoningTokens int    `json:"reasoning_tokens,omitempty"` // 仅管理员可见
	ReasoningEffort string `json:"reasoning_effort,omitempty"` // 仅管理员可见
	Detail          string `json:"detail,omitempty"`
}

type DegradationModelItem struct {
	ModelName       string                     `json:"model_name"`
	Enabled         bool                       `json:"enabled"`
	ReasoningEffort string                     `json:"reasoning_effort,omitempty"` // 仅管理员可见
	Protocol        string                     `json:"protocol,omitempty"`         // 仅管理员可见
	PassRate        float64                    `json:"pass_rate"`
	TotalExecutions int64                      `json:"total_executions"`
	AvgLatencyMs    int                        `json:"avg_latency_ms"`
	Probes          []DegradationProbeTimeline `json:"probes"`
	LatestSnapshot  *DegradationSnapshotItem   `json:"latest_snapshot,omitempty"`
}

type DegradationChannelGroup struct {
	ChannelID   int                    `json:"channel_id,omitempty"` // 普通用户脱敏时为 0
	ChannelName string                 `json:"channel_name"`
	Models      []DegradationModelItem `json:"models"`
}

type DegradationOverviewResponse struct {
	Stats    DegradationOverviewStats  `json:"stats"`
	Channels []DegradationChannelGroup `json:"channels"`
}

func configuredDegradationChannelName(target degradation_setting.DetectionTarget, channel *model.Channel) string {
	if name := strings.TrimSpace(target.ChannelName); name != "" {
		return name
	}
	if channel != nil {
		return channel.Name
	}
	return ""
}

var (
	overviewCacheMutex   sync.RWMutex
	overviewComputeMutex sync.Mutex
	overviewRefreshing   atomic.Bool
	cachedOverview       *DegradationOverviewResponse
	cachedAt             time.Time
)

const overviewCacheTTL = 30 * time.Second

// RefreshDegradationOverviewCache recomputes the shared overview snapshot after
// a probe round finishes. The DB work runs under the compute mutex so cache
// readers are never blocked by queries.
func RefreshDegradationOverviewCache() {
	overviewComputeMutex.Lock()
	defer overviewComputeMutex.Unlock()
	res := computeDegradationOverview()
	overviewCacheMutex.Lock()
	cachedOverview = res
	cachedAt = time.Now()
	overviewCacheMutex.Unlock()
}

// getOrComputeDegradationOverview serves the cached snapshot and, once it goes
// stale, kicks off a single-flight background recompute instead of blocking the
// request on the (potentially heavy) 24h-window aggregation. The returned
// snapshot may be nil before the first compute lands; callers must tolerate it.
func getOrComputeDegradationOverview() *DegradationOverviewResponse {
	overviewCacheMutex.RLock()
	cached := cachedOverview
	fresh := cached != nil && time.Since(cachedAt) < overviewCacheTTL
	overviewCacheMutex.RUnlock()
	if fresh {
		return cached
	}

	if overviewRefreshing.CompareAndSwap(false, true) {
		go func() {
			defer overviewRefreshing.Store(false)
			RefreshDegradationOverviewCache()
		}()
	}
	return cached
}

func computeDegradationOverview() *DegradationOverviewResponse {
	setting := degradation_setting.GetDegradationSetting()
	now := time.Now()

	nextRunSecs := 0
	aggregationError := false
	if setting.Enabled {
		latestTasks, err := model.GetLatestScheduledSystemTasks([]string{model.SystemTaskTypeDegradationCheck})
		if err != nil {
			common.SysError(fmt.Sprintf("failed to load degradation schedule for overview: %v", err))
			aggregationError = true
		} else if latest := latestTasks[model.SystemTaskTypeDegradationCheck]; latest != nil &&
			latest.Status != model.SystemTaskStatusPending && latest.Status != model.SystemTaskStatusRunning {
			intervalMinutes := setting.IntervalMinutes
			if intervalMinutes <= 0 {
				intervalMinutes = degradation_setting.DefaultIntervalMinutes
			}
			nextRunSecs = max(0, int(latest.UpdatedAt+int64(intervalMinutes)*60-now.Unix()))
		}
	}

	if len(setting.Targets) == 0 {
		return &DegradationOverviewResponse{
			Stats: DegradationOverviewStats{
				PassRate:         100.0,
				NextRunSeconds:   nextRunSecs,
				Enabled:          setting.Enabled,
				AggregationError: aggregationError,
			},
			Channels: []DegradationChannelGroup{},
		}
	}

	since24h := now.Add(-24 * time.Hour)

	type key struct {
		channelID int
		modelName string
		probeID   string
	}

	// targetStat accumulates SQL-aggregated counts for one probe target.
	type targetStat struct {
		total      int64
		passed     int64
		mismatched int64
		failed     int64 // error + timeout
		latencySum int64
	}

	channelsByID := make(map[int]*model.Channel, len(setting.Targets))
	if len(setting.Targets) > 0 {
		channelIDs := make([]int, 0, len(setting.Targets))
		for _, target := range setting.Targets {
			channelIDs = append(channelIDs, target.ChannelID)
		}
		channels, err := model.GetChannelsByIds(channelIDs)
		if err != nil {
			common.SysError(fmt.Sprintf("failed to load degradation target channels: %v", err))
			aggregationError = true
		} else {
			for _, ch := range channels {
				channelsByID[ch.Id] = ch
			}
		}
	}

	statRows, err := model.GetDegradationLogStatsSince(since24h)
	if err != nil {
		common.SysError(fmt.Sprintf("failed to aggregate degradation log stats for overview: %v", err))
		statRows = []model.DegradationLogStatRow{}
		aggregationError = true
	}

	statsByKey := make(map[key]*targetStat)
	for _, row := range statRows {
		k := key{channelID: row.ChannelId, modelName: row.ModelName, probeID: row.ProbeId}
		st := statsByKey[k]
		if st == nil {
			st = &targetStat{}
			statsByKey[k] = st
		}
		st.total += row.LogCount
		st.latencySum += row.LatencySum
		switch row.Status {
		case model.DegradationStatusPassed:
			st.passed += row.LogCount
		case model.DegradationStatusMismatched:
			st.mismatched += row.LogCount
		case model.DegradationStatusError, model.DegradationStatusTimeout:
			st.failed += row.LogCount
		}
	}

	type resolvedModelTarget struct {
		modelName        string
		binding          degradation_setting.ModelProbeBinding
		hasBinding       bool
		applicableProbes []degradation_setting.ProbeConfig
	}
	type resolvedChannelTarget struct {
		target  degradation_setting.DetectionTarget
		channel *model.Channel
		models  []resolvedModelTarget
	}

	var targetKeys []model.DegradationTargetKey
	probeMap := make(map[string]degradation_setting.ProbeConfig, len(setting.Probes))
	for _, p := range setting.Probes {
		probeMap[p.ID] = p
	}

	resolvedTargets := make([]resolvedChannelTarget, 0, len(setting.Targets))
	for _, target := range setting.Targets {
		channel := channelsByID[target.ChannelID]
		if channel == nil {
			continue
		}

		models := target.Models
		if len(models) == 0 {
			models = channel.GetModels()
		}

		bindingsMap := make(map[string]degradation_setting.ModelProbeBinding, len(target.Bindings))
		for _, b := range target.Bindings {
			bindingsMap[b.ModelName] = b
		}

		resolvedModels := make([]resolvedModelTarget, 0, len(models))
		for _, m := range models {
			binding, hasBinding := bindingsMap[m]
			var bindingPtr *degradation_setting.ModelProbeBinding
			if hasBinding {
				bCopy := binding
				bindingPtr = &bCopy
			}
			applicableProbes := applicableProbesForBinding(setting, probeMap, bindingPtr)
			for _, p := range applicableProbes {
				targetKeys = append(targetKeys, model.DegradationTargetKey{
					ChannelId: target.ChannelID,
					ModelName: m,
					ProbeId:   p.ID,
				})
			}
			resolvedModels = append(resolvedModels, resolvedModelTarget{
				modelName:        m,
				binding:          binding,
				hasBinding:       hasBinding,
				applicableProbes: applicableProbes,
			})
		}

		resolvedTargets = append(resolvedTargets, resolvedChannelTarget{
			target:  target,
			channel: channel,
			models:  resolvedModels,
		})
	}

	recentLogsByTarget, recentLogsErr := model.GetDegradationRecentLogsByTarget(targetKeys, DegradationTimelineSlots)
	if recentLogsErr != nil {
		common.SysError(fmt.Sprintf("failed to load recent degradation logs for overview: %v", recentLogsErr))
		aggregationError = true
	}

	activeTargetsCount := 0
	// Determine upfront whether any enabled target has executions within the
	// 24-hour window. If so, all models and probes strictly report within that
	// window without mixing in >24h historical rows; otherwise the overview
	// falls back to the recent slot history across all targets consistently.
	var global24hTotal int64
	for _, rt := range resolvedTargets {
		for _, rm := range rt.models {
			isEnabled := rt.channel.Status == common.ChannelStatusEnabled
			if rm.hasBinding {
				isEnabled = isEnabled && rm.binding.Enabled
			}
			if !isEnabled {
				continue
			}
			for _, p := range rm.applicableProbes {
				k := key{channelID: rt.target.ChannelID, modelName: rm.modelName, probeID: p.ID}
				if pStat := statsByKey[k]; pStat != nil {
					global24hTotal += pStat.total
				}
			}
		}
	}
	use24h := global24hTotal > 0

	var globalAgg targetStat
	channelGroups := make([]DegradationChannelGroup, 0, len(resolvedTargets))

	for _, rt := range resolvedTargets {
		target := rt.target
		channel := rt.channel

		modelItems := make([]DegradationModelItem, 0, len(rt.models))
		for _, rm := range rt.models {
			m := rm.modelName
			binding := rm.binding
			hasBinding := rm.hasBinding
			applicableProbes := rm.applicableProbes

			isEnabled := channel.Status == common.ChannelStatusEnabled
			if hasBinding {
				isEnabled = isEnabled && binding.Enabled
			}
			if isEnabled {
				activeTargetsCount++
			}

			var modelAgg targetStat
			probeTimelines := make([]DegradationProbeTimeline, 0, len(applicableProbes))

			for _, p := range applicableProbes {
				k := key{channelID: target.ChannelID, modelName: m, probeID: p.ID}
				var p24h targetStat
				if pStat := statsByKey[k]; pStat != nil {
					p24h = *pStat
				}

				targetKey := model.DegradationTargetKey{
					ChannelId: target.ChannelID,
					ModelName: m,
					ProbeId:   p.ID,
				}
				targetLogs := recentLogsByTarget[targetKey]
				slots := make([]DegradationSlotItem, DegradationTimelineSlots)
				n := len(targetLogs)
				if n > DegradationTimelineSlots {
					n = DegradationTimelineSlots
				}
				startIdx := DegradationTimelineSlots - n
				var slotStat targetStat
				for i := 0; i < n; i++ {
					l := targetLogs[n-1-i]
					slotStat.total++
					slotStat.latencySum += int64(l.LatencyMs)
					switch l.Status {
					case model.DegradationStatusPassed:
						slotStat.passed++
					case model.DegradationStatusMismatched:
						slotStat.mismatched++
					case model.DegradationStatusError, model.DegradationStatusTimeout:
						slotStat.failed++
					}
					slots[startIdx+i] = DegradationSlotItem{
						ID:              l.ID,
						Time:            l.CreatedAt.Format(time.RFC3339),
						Status:          l.Status,
						LatencyMs:       l.LatencyMs,
						TokenCount:      l.TokenCount,
						ReasoningTokens: l.ReasoningTokens,
						Detail:          l.Detail,
					}
				}

				effectiveStat := p24h
				if !use24h {
					effectiveStat = slotStat
				}

				modelAgg.total += effectiveStat.total
				modelAgg.passed += effectiveStat.passed
				modelAgg.mismatched += effectiveStat.mismatched
				modelAgg.failed += effectiveStat.failed
				modelAgg.latencySum += effectiveStat.latencySum

				if isEnabled {
					// 已暂停的模型不再巡检，其残留历史只保留在模型维度里，
					// 不计入全局口径（与前端隐藏暂停模型的展示一致）。
					globalAgg.total += effectiveStat.total
					globalAgg.passed += effectiveStat.passed
					globalAgg.mismatched += effectiveStat.mismatched
					globalAgg.failed += effectiveStat.failed
				}

				pTotal := effectiveStat.total
				pPassRate := 100.0
				if pTotal > 0 {
					pPassRate = float64(effectiveStat.passed) / float64(pTotal) * 100.0
				}
				probeTimelines = append(probeTimelines, DegradationProbeTimeline{
					ProbeID:         p.ID,
					ProbeName:       p.Name,
					PassRate:        pPassRate,
					TotalExecutions: pTotal,
					Slots:           slots,
				})
			}

			mPassRate := 100.0
			avgLatency := 0
			if modelAgg.total > 0 {
				mPassRate = float64(modelAgg.passed) / float64(modelAgg.total) * 100.0
				avgLatency = int(modelAgg.latencySum / modelAgg.total)
			}

			var latestLog *model.DegradationCheckLog
			for _, p := range applicableProbes {
				targetKey := model.DegradationTargetKey{
					ChannelId: target.ChannelID,
					ModelName: m,
					ProbeId:   p.ID,
				}
				if targetLogs, ok := recentLogsByTarget[targetKey]; ok && len(targetLogs) > 0 {
					if latestLog == nil || targetLogs[0].ID > latestLog.ID {
						llCopy := targetLogs[0]
						latestLog = &llCopy
					}
				}
			}

			var latestSnapshot *DegradationSnapshotItem
			if latestLog != nil {
				latestSnapshot = &DegradationSnapshotItem{
					Time:            latestLog.CreatedAt.Format(time.RFC3339),
					Status:          latestLog.Status,
					ProbeName:       latestLog.ProbeName,
					LatencyMs:       latestLog.LatencyMs,
					TokenCount:      latestLog.TokenCount,
					ReasoningTokens: latestLog.ReasoningTokens,
					ReasoningEffort: binding.ReasoningEffort,
					Detail:          latestLog.Detail,
				}
			}

			modelItems = append(modelItems, DegradationModelItem{
				ModelName:       m,
				Enabled:         isEnabled,
				ReasoningEffort: binding.ReasoningEffort,
				Protocol:        binding.Protocol,
				PassRate:        mPassRate,
				TotalExecutions: modelAgg.total,
				AvgLatencyMs:    avgLatency,
				Probes:          probeTimelines,
				LatestSnapshot:  latestSnapshot,
			})
		}

		channelGroups = append(channelGroups, DegradationChannelGroup{
			ChannelID:   target.ChannelID,
			ChannelName: configuredDegradationChannelName(target, channel),
			Models:      modelItems,
		})
	}

	passRate := 100.0
	if globalAgg.total > 0 {
		passRate = float64(globalAgg.passed) / float64(globalAgg.total) * 100.0
	}

	return &DegradationOverviewResponse{
		Stats: DegradationOverviewStats{
			PassRate:         passRate,
			TotalExecutions:  int(globalAgg.total),
			MismatchCount:    int(globalAgg.mismatched),
			ErrorCount:       int(globalAgg.failed),
			ActiveTargets:    activeTargetsCount,
			NextRunSeconds:   nextRunSecs,
			Enabled:          setting.Enabled,
			AggregationError: aggregationError,
		},
		Channels: channelGroups,
	}
}

// maskedNodeName derives a stable label using the server's private CryptoSecret,
// so public labels cannot be computed by enumerating channel IDs alone.
func maskedNodeName(channelID int) string {
	digest := common.GenerateHMAC("degradation-node:" + strconv.Itoa(channelID))
	return "Node-" + strings.ToUpper(digest[:12])
}

// GET /api/degradation/overview
func GetDegradationOverview(c *gin.Context) {
	raw := getOrComputeDegradationOverview()
	if raw == nil {
		// First request after boot: the background recompute has not landed
		// yet, serve an empty shell (with the live enabled flag) instead of
		// blocking on the aggregation.
		raw = &DegradationOverviewResponse{}
		raw.Stats.Enabled = degradation_setting.GetDegradationSetting().Enabled
	}
	role := c.GetInt("role")
	canReadDetails := role >= common.RoleAdminUser && authz.Can(c.GetInt("id"), role, authz.ChannelRead)
	if c.GetBool("use_access_token") && !c.GetBool("access_token_legacy") {
		canReadDetails = canReadDetails && service.AccessTokenScopeGranted(c.GetStringSlice("access_token_scopes"), service.AccessTokenScopeOf(authz.ChannelRead))
	}
	setting := degradation_setting.GetDegradationSetting()

	// 深度复制并根据权限与脱敏设置脱敏
	res := DegradationOverviewResponse{
		Stats:    raw.Stats,
		Channels: make([]DegradationChannelGroup, 0, len(raw.Channels)),
	}

	for _, ch := range raw.Channels {
		chCopy := DegradationChannelGroup{
			ChannelID:   ch.ChannelID,
			ChannelName: ch.ChannelName,
			Models:      make([]DegradationModelItem, 0, len(ch.Models)),
		}

		if !canReadDetails && setting.PublicMaskTopology {
			chCopy.ChannelName = maskedNodeName(ch.ChannelID)
			chCopy.ChannelID = 0
		}

		for _, m := range ch.Models {
			mCopy := DegradationModelItem{
				ModelName:       m.ModelName,
				Enabled:         m.Enabled,
				PassRate:        m.PassRate,
				TotalExecutions: m.TotalExecutions,
				AvgLatencyMs:    m.AvgLatencyMs,
				Probes:          make([]DegradationProbeTimeline, 0, len(m.Probes)),
			}

			for _, p := range m.Probes {
				pCopy := DegradationProbeTimeline{
					ProbeID:         p.ProbeID,
					ProbeName:       p.ProbeName,
					PassRate:        p.PassRate,
					TotalExecutions: p.TotalExecutions,
					Slots:           make([]DegradationSlotItem, len(p.Slots)),
				}
				for sIdx, slot := range p.Slots {
					slotCopy := slot
					if !canReadDetails {
						slotCopy.ID = 0
						slotCopy.ReasoningTokens = 0
						slotCopy.Detail = ""
					}
					pCopy.Slots[sIdx] = slotCopy
				}
				mCopy.Probes = append(mCopy.Probes, pCopy)
			}

			if canReadDetails {
				mCopy.ReasoningEffort = m.ReasoningEffort
				mCopy.Protocol = m.Protocol
			}

			if m.LatestSnapshot != nil {
				sCopy := *m.LatestSnapshot
				if !canReadDetails {
					sCopy.ReasoningEffort = ""
					sCopy.ReasoningTokens = 0
					sCopy.Detail = ""
				}
				mCopy.LatestSnapshot = &sCopy
			}

			chCopy.Models = append(chCopy.Models, mCopy)
		}
		res.Channels = append(res.Channels, chCopy)
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    res,
	})
}

// GET /api/degradation/logs (AdminAuth)
func GetDegradationLogs(c *gin.Context) {
	channelID, _ := strconv.Atoi(c.Query("channel_id"))
	modelName := c.Query("model_name")
	status, _ := strconv.Atoi(c.Query("status"))
	logID, _ := strconv.ParseInt(c.Query("log_id"), 10, 64)
	if logID <= 0 {
		logID, _ = strconv.ParseInt(c.Query("id"), 10, 64)
	}
	if logID > 0 {
		log, err := model.GetDegradationLogById(logID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				c.JSON(http.StatusOK, gin.H{
					"success": true,
					"message": "",
					"data": gin.H{
						"items": []*model.DegradationCheckLog{},
						"total": 0,
					},
				})
				return
			}
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": err.Error(),
			})
			return
		}
		if (channelID > 0 && log.ChannelId != channelID) ||
			(modelName != "" && log.ModelName != modelName) ||
			(status > 0 && log.Status != status) {
			c.JSON(http.StatusOK, gin.H{
				"success": true,
				"message": "",
				"data": gin.H{
					"items": []*model.DegradationCheckLog{},
					"total": 0,
				},
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"message": "",
			"data": gin.H{
				"items": []*model.DegradationCheckLog{log},
				"total": 1,
			},
		})
		return
	}
	page, _ := strconv.Atoi(c.Query("page"))
	pageSize, _ := strconv.Atoi(c.Query("page_size"))

	logs, total, err := model.GetDegradationLogsPaged(channelID, modelName, status, page, pageSize)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"items": logs,
			"total": total,
		},
	})
}

// degradationRequestCoveredByActive reports whether an already-active
// degradation task will actually produce the results the caller asked for.
// Full rounds only cover another full-round request: their captured execution
// targets are not persisted, so live settings cannot prove single-target
// coverage. A single-target task covers its own channel/model combination.
func degradationRequestCoveredByActive(active *model.SystemTask, filter degradationTargetFilter) bool {
	var activeFilter degradationTargetFilter
	if err := active.DecodePayload(&activeFilter); err != nil {
		return false
	}
	if activeFilter.ChannelID == 0 {
		return filter.ChannelID == 0
	}
	return activeFilter.ChannelID == filter.ChannelID && activeFilter.ModelName == filter.ModelName
}

// POST /api/degradation/run (AdminAuth) 手动触发一轮
func RunDegradationCheck(c *gin.Context) {
	if !degradation_setting.GetDegradationSetting().Enabled {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": "degradation check is disabled",
		})
		return
	}

	active, created, err := service.EnqueueSystemTask(model.SystemTaskTypeDegradationCheck, nil)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": fmt.Sprintf("failed to enqueue degradation task: %v", err),
		})
		return
	}

	if !created {
		// Tasks of this type dedupe by active row, so the request only
		// succeeds when the running task already covers it. Otherwise it
		// would be silently dropped while claiming to have run.
		if !degradationRequestCoveredByActive(active, degradationTargetFilter{}) {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "a single-target degradation check is already running, retry after it finishes",
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"message": "degradation check task already active, request merged into the running round",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "degradation check task enqueued",
	})
}

// POST /api/degradation/run-target (AdminAuth) 手动单测某个目标（入队异步执行，结果写入巡检日志）
func RunTargetDegradationCheck(c *gin.Context) {
	var req struct {
		ChannelID int    `json:"channel_id"`
		ModelName string `json:"model_name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "invalid request body"})
		return
	}
	if req.ChannelID <= 0 || req.ModelName == "" {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "channel_id and model_name are required"})
		return
	}

	setting := degradation_setting.GetDegradationSetting()
	if !setting.Enabled {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "degradation check is disabled"})
		return
	}
	if len(setting.Probes) == 0 {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "no probes configured"})
		return
	}

	if channel, err := model.GetChannelById(req.ChannelID, true); err != nil || channel == nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "channel not found"})
		return
	}

	active, created, err := service.EnqueueSystemTask(model.SystemTaskTypeDegradationCheck, degradationTargetFilter{
		ChannelID: req.ChannelID,
		ModelName: req.ModelName,
	})
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": fmt.Sprintf("failed to enqueue degradation task: %v", err),
		})
		return
	}

	if !created {
		if !degradationRequestCoveredByActive(active, degradationTargetFilter{
			ChannelID: req.ChannelID,
			ModelName: req.ModelName,
		}) {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "another degradation check task is already running, retry after it finishes",
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"message": "degradation check task already active, request merged into the running round",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "target probe task enqueued, results will be written to check logs",
	})
}
