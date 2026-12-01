package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/degradation_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupDegradationOverviewTest(t *testing.T, targets, probes string) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.DegradationCheckLog{}, &model.SystemTask{}, &model.SystemTaskLock{}))
	origDB := model.DB
	model.DB = db
	oldSetting := degradation_setting.GetDegradationSetting()
	oldJSON, err := common.Marshal(oldSetting)
	require.NoError(t, err)
	common.OptionMapRWMutex.Lock()
	err = config.UpdateConfigFromMap(config.GlobalConfig.Get("degradation_setting"), map[string]string{
		"targets": targets, "probes": probes,
	})
	common.OptionMapRWMutex.Unlock()
	require.NoError(t, err)
	overviewCacheMutex.Lock()
	oldCache, oldAt := cachedOverview, cachedAt
	cachedOverview = nil
	overviewCacheMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		err := common.Unmarshal(oldJSON, config.GlobalConfig.Get("degradation_setting"))
		common.OptionMapRWMutex.Unlock()
		assert.NoError(t, err)
		overviewCacheMutex.Lock()
		cachedOverview, cachedAt = oldCache, oldAt
		overviewCacheMutex.Unlock()
		model.DB = origDB
		assert.NoError(t, sqlDB.Close())
	})
}

func getDegradationOverviewForTest(t *testing.T) DegradationOverviewResponse {
	t.Helper()
	RefreshDegradationOverviewCache()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/degradation/overview", nil)
	c.Set("role", common.RoleAdminUser)
	GetDegradationOverview(c)
	require.Equal(t, http.StatusOK, w.Code)
	var response struct {
		Success bool                        `json:"success"`
		Data    DegradationOverviewResponse `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &response))
	require.True(t, response.Success)
	return response.Data
}

func TestDegradationOverviewEmptyCollections(t *testing.T) {
	for _, tc := range []struct{ name, targets, models, probes string }{
		{"no targets", `[]`, "m1", `[]`},
		{"no probes", `[{"channel_id":98001,"models":["m1"]}]`, "m1", `[]`},
		{"no channel models", `[{"channel_id":98001}]`, "", `[]`},
		{"deleted bound probe", `[{"channel_id":98001,"models":["m1"],"bindings":[{"model_name":"m1","enabled":true,"probe_ids":["deleted"]}]}]`, "m1", `[{"id":"p1","name":"Probe"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDegradationOverviewTest(t, tc.targets, tc.probes)
			require.NoError(t, model.DB.Create(&model.Channel{Id: 98001, Name: "test", Models: tc.models, Status: common.ChannelStatusEnabled}).Error)
			response := getDegradationOverviewForTest(t)
			require.NotNil(t, response.Channels)
			for _, channel := range response.Channels {
				require.NotNil(t, channel.Models)
				for _, item := range channel.Models {
					assert.NotNil(t, item.Probes)
					assert.Empty(t, item.Probes)
				}
			}
		})
	}
}

func TestDegradationOverviewRetainsExecutionWeights(t *testing.T) {
	setupDegradationOverviewTest(t, `[{"channel_id":98002,"models":["m1","m2"]}]`, `[{"id":"p1","name":"Probe"}]`)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 98002, Name: "test", Models: "m1,m2", Status: common.ChannelStatusEnabled}).Error)
	logs := []*model.DegradationCheckLog{
		{ChannelId: 98002, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusPassed},
		{ChannelId: 98002, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusPassed},
		{ChannelId: 98002, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusPassed},
		{ChannelId: 98002, ModelName: "m2", ProbeId: "p1", Status: model.DegradationStatusMismatched},
	}
	_, err := model.RecordBatchDegradationLogs(logs)
	require.NoError(t, err)
	response := getDegradationOverviewForTest(t)
	require.Len(t, response.Channels, 1)
	require.Len(t, response.Channels[0].Models, 2)
	assert.Equal(t, int64(3), response.Channels[0].Models[0].TotalExecutions)
	assert.Equal(t, int64(1), response.Channels[0].Models[1].TotalExecutions)
	assert.Equal(t, 75.0, response.Stats.PassRate)
}

func TestDegradationOverviewAssociatesFullModelName(t *testing.T) {
	name := strings.Repeat("m", 129)
	targets, err := common.Marshal([]degradation_setting.DetectionTarget{{ChannelID: 98003, Models: []string{name}}})
	require.NoError(t, err)
	setupDegradationOverviewTest(t, string(targets), `[{"id":"p1","name":"Probe"}]`)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 98003, Name: "test", Models: name, Status: common.ChannelStatusEnabled}).Error)
	require.NoError(t, model.RecordDegradationLog(&model.DegradationCheckLog{ChannelId: 98003, ModelName: name, ProbeId: "p1", Status: model.DegradationStatusMismatched, CreatedAt: time.Now()}))
	response := getDegradationOverviewForTest(t)
	require.Len(t, response.Channels, 1)
	require.Len(t, response.Channels[0].Models, 1)
	assert.Equal(t, 0.0, response.Channels[0].Models[0].PassRate)
	assert.Equal(t, 1, response.Stats.TotalExecutions)
}

func TestDegradationOverviewUsesConfiguredChannelName(t *testing.T) {
	setupDegradationOverviewTest(t, `[{"channel_id":980031,"channel_name":"Configured label","models":["m1"]}]`, `[{"id":"p1","name":"Probe"}]`)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 980031, Name: "Database label", Models: "m1", Status: common.ChannelStatusEnabled}).Error)
	response := computeDegradationOverview()
	require.Len(t, response.Channels, 1)
	assert.Equal(t, "Configured label", response.Channels[0].ChannelName)
}

func TestDegradationOverviewRespectsChannelReadPermission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupDegradationOverviewTest(t,
		`[{"channel_id":98004,"models":["m1"],"bindings":[{"model_name":"m1","enabled":true,"reasoning_effort":"high","protocol":"anthropic"}]}]`,
		`[{"id":"p1","name":"Probe"}]`,
	)
	previousMaster, previousRedis := common.IsMasterNode, common.RedisEnabled
	common.IsMasterNode, common.RedisEnabled = true, false
	t.Cleanup(func() { common.IsMasterNode, common.RedisEnabled = previousMaster, previousRedis })
	require.NoError(t, model.DB.AutoMigrate(&model.CasbinRule{}, &model.AuthzRole{}))
	require.NoError(t, authz.Init(model.DB))
	require.NoError(t, model.DB.Create(&model.Channel{Id: 98004, Name: "Private Channel", Models: "m1", Status: common.ChannelStatusEnabled}).Error)
	require.NoError(t, model.RecordDegradationLog(&model.DegradationCheckLog{
		ChannelId: 98004, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusPassed,
		CreatedAt: time.Now(), ReasoningTokens: 120, Detail: "private diagnostic",
	}))
	RefreshDegradationOverviewCache()

	for _, maskTopology := range []bool{true, false} {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
			"degradation_setting.public_mask_topology": strconv.FormatBool(maskTopology),
		}))
		for _, test := range []struct {
			name        string
			role        int
			revoked     bool
			wantDetails bool
		}{
			{name: "authorized admin", role: common.RoleAdminUser, wantDetails: true},
			{name: "revoked admin", role: common.RoleAdminUser, revoked: true},
			{name: "regular user", role: common.RoleCommonUser},
			{name: "root bypass", role: common.RoleRootUser, revoked: true, wantDetails: true},
		} {
			t.Run(test.name+"/mask="+strconv.FormatBool(maskTopology), func(t *testing.T) {
				granted := !test.revoked && test.role >= common.RoleAdminUser
				require.NoError(t, authz.SetUserPermissions(101, authz.PermissionsMap{
					authz.ResourceChannel: {authz.ActionRead: granted},
				}))
				require.Equal(t, test.wantDetails, authz.Can(101, test.role, authz.ChannelRead))
				response := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(response)
				c.Request = httptest.NewRequest(http.MethodGet, "/api/degradation/overview", nil)
				c.Set("id", 101)
				c.Set("role", test.role)
				GetDegradationOverview(c)
				var body struct {
					Success bool                        `json:"success"`
					Data    DegradationOverviewResponse `json:"data"`
				}
				require.Equal(t, http.StatusOK, response.Code)
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
				require.True(t, body.Success)
				require.Len(t, body.Data.Channels, 1)
				channel := body.Data.Channels[0]
				if maskTopology && !test.wantDetails {
					assert.Zero(t, channel.ChannelID)
					assert.NotEqual(t, "Private Channel", channel.ChannelName)
				} else {
					assert.Equal(t, 98004, channel.ChannelID)
					assert.Equal(t, "Private Channel", channel.ChannelName)
				}
				require.Len(t, channel.Models, 1)
				item := channel.Models[0]
				require.NotNil(t, item.LatestSnapshot)
				assert.Equal(t, int64(1), item.TotalExecutions)
				if test.wantDetails {
					assert.Equal(t, "high", item.ReasoningEffort)
					assert.Equal(t, "anthropic", item.Protocol)
					assert.Equal(t, "high", item.LatestSnapshot.ReasoningEffort)
					assert.Equal(t, 120, item.LatestSnapshot.ReasoningTokens)
					assert.Equal(t, "private diagnostic", item.LatestSnapshot.Detail)
				} else {
					assert.Empty(t, item.ReasoningEffort)
					assert.Empty(t, item.Protocol)
					assert.Empty(t, item.LatestSnapshot.ReasoningEffort)
					assert.Zero(t, item.LatestSnapshot.ReasoningTokens)
					assert.Empty(t, item.LatestSnapshot.Detail)
				}
			})
		}
	}
}

func TestDegradationOverviewExcludesInactiveChannelsAndRetainsHistory(t *testing.T) {
	for _, tc := range []struct {
		name          string
		channelStatus int
		modelEnabled  bool
		wantActive    int
	}{
		{"enabled", common.ChannelStatusEnabled, true, 1},
		{"manually disabled", common.ChannelStatusManuallyDisabled, true, 0},
		{"automatically disabled", common.ChannelStatusAutoDisabled, true, 0},
		{"paused model", common.ChannelStatusEnabled, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDegradationOverviewTest(t,
				`[{"channel_id":98005,"models":["m1"],"bindings":[{"model_name":"m1","enabled":`+strconv.FormatBool(tc.modelEnabled)+`}]}]`,
				`[{"id":"p1","name":"Probe"}]`,
			)
			require.NoError(t, model.DB.Create(&model.Channel{Id: 98005, Name: "test", Models: "m1", Status: tc.channelStatus}).Error)
			require.NoError(t, model.RecordDegradationLog(&model.DegradationCheckLog{
				ChannelId: 98005, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusMismatched,
			}))

			response := getDegradationOverviewForTest(t)
			assert.Equal(t, tc.wantActive, response.Stats.ActiveTargets)
			assert.Equal(t, tc.wantActive, response.Stats.TotalExecutions)
			assert.Equal(t, tc.wantActive, response.Stats.MismatchCount)
			require.Len(t, response.Channels, 1)
			require.Len(t, response.Channels[0].Models, 1)
			item := response.Channels[0].Models[0]
			assert.Equal(t, tc.wantActive > 0, item.Enabled)
			assert.Equal(t, int64(1), item.TotalExecutions)
			require.NotNil(t, item.LatestSnapshot)
			assert.Equal(t, model.DegradationStatusMismatched, item.LatestSnapshot.Status)

			if tc.channelStatus != common.ChannelStatusEnabled {
				require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 98005).Update("status", common.ChannelStatusEnabled).Error)
				response = getDegradationOverviewForTest(t)
				assert.Equal(t, 1, response.Stats.ActiveTargets)
				assert.Equal(t, 1, response.Stats.TotalExecutions)
				assert.True(t, response.Channels[0].Models[0].Enabled)
			}
		})
	}
}

func TestDegradationOverviewSixtySlotsAndLogQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupDegradationOverviewTest(t,
		`[{"channel_id":98006,"models":["m1"]}]`,
		`[{"id":"p1","name":"Probe 1"}]`,
	)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 98006, Name: "test-60", Models: "m1", Status: common.ChannelStatusEnabled}).Error)

	now := time.Now()
	log1 := &model.DegradationCheckLog{
		ChannelId: 98006, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusPassed,
		LatencyMs: 120, TokenCount: 50, ReasoningTokens: 20, Detail: "run 1 passed", CreatedAt: now.Add(-3 * time.Minute),
	}
	log2 := &model.DegradationCheckLog{
		ChannelId: 98006, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusMismatched,
		LatencyMs: 250, TokenCount: 60, ReasoningTokens: 25, Detail: "run 2 mismatch", CreatedAt: now.Add(-2 * time.Minute),
	}
	log3 := &model.DegradationCheckLog{
		ChannelId: 98006, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusError,
		LatencyMs: 500, TokenCount: 10, ReasoningTokens: 0, Detail: "run 3 error", CreatedAt: now.Add(-1 * time.Minute),
	}
	require.NoError(t, model.RecordDegradationLog(log1))
	require.NoError(t, model.RecordDegradationLog(log2))
	require.NoError(t, model.RecordDegradationLog(log3))

	overview := getDegradationOverviewForTest(t)
	require.Len(t, overview.Channels, 1)
	require.Len(t, overview.Channels[0].Models, 1)
	m := overview.Channels[0].Models[0]
	require.Len(t, m.Probes, 1)
	p := m.Probes[0]

	// Must have exactly 60 slots (DegradationTimelineSlots)
	require.Len(t, p.Slots, DegradationTimelineSlots)

	// Since only 3 runs exist, the first 57 slots must be empty (Status = 0)
	for i := 0; i < DegradationTimelineSlots-3; i++ {
		assert.Equal(t, 0, p.Slots[i].Status)
		assert.Zero(t, p.Slots[i].ID)
	}

	// The last 3 slots must be the 3 runs in chronological order (oldest to newest)
	s1 := p.Slots[DegradationTimelineSlots-3]
	s2 := p.Slots[DegradationTimelineSlots-2]
	s3 := p.Slots[DegradationTimelineSlots-1]
	assert.Equal(t, log1.ID, s1.ID)
	assert.Equal(t, model.DegradationStatusPassed, s1.Status)
	assert.Equal(t, log2.ID, s2.ID)
	assert.Equal(t, model.DegradationStatusMismatched, s2.Status)
	assert.Equal(t, log3.ID, s3.ID)
	assert.Equal(t, model.DegradationStatusError, s3.Status)

	// Admin with ChannelRead permission (or Root user) can read details
	wRoot := httptest.NewRecorder()
	cRoot, _ := gin.CreateTestContext(wRoot)
	cRoot.Request = httptest.NewRequest(http.MethodGet, "/api/degradation/overview", nil)
	cRoot.Set("role", common.RoleRootUser)
	GetDegradationOverview(cRoot)
	require.Equal(t, http.StatusOK, wRoot.Code)
	var rootResp struct {
		Success bool                        `json:"success"`
		Data    DegradationOverviewResponse `json:"data"`
	}
	require.NoError(t, common.Unmarshal(wRoot.Body.Bytes(), &rootResp))
	require.True(t, rootResp.Success)
	pRoot := rootResp.Data.Channels[0].Models[0].Probes[0]

	s1Root := pRoot.Slots[DegradationTimelineSlots-3]
	s2Root := pRoot.Slots[DegradationTimelineSlots-2]
	s3Root := pRoot.Slots[DegradationTimelineSlots-1]

	assert.Equal(t, log1.ID, s1Root.ID)
	assert.Equal(t, model.DegradationStatusPassed, s1Root.Status)
	assert.Equal(t, 120, s1Root.LatencyMs)
	assert.Equal(t, "run 1 passed", s1Root.Detail)
	assert.Equal(t, 20, s1Root.ReasoningTokens)

	assert.Equal(t, log2.ID, s2Root.ID)
	assert.Equal(t, model.DegradationStatusMismatched, s2Root.Status)
	assert.Equal(t, 250, s2Root.LatencyMs)
	assert.Equal(t, "run 2 mismatch", s2Root.Detail)
	assert.Equal(t, 25, s2Root.ReasoningTokens)

	assert.Equal(t, log3.ID, s3Root.ID)
	assert.Equal(t, model.DegradationStatusError, s3Root.Status)
	assert.Equal(t, 500, s3Root.LatencyMs)
	assert.Equal(t, "run 3 error", s3Root.Detail)
	assert.Equal(t, 0, s3Root.ReasoningTokens)

	// Regular user without permission has details desensitized
	wUser := httptest.NewRecorder()
	cUser, _ := gin.CreateTestContext(wUser)
	cUser.Request = httptest.NewRequest(http.MethodGet, "/api/degradation/overview", nil)
	cUser.Set("role", common.RoleCommonUser)
	GetDegradationOverview(cUser)
	require.Equal(t, http.StatusOK, wUser.Code)
	var userResp struct {
		Success bool                        `json:"success"`
		Data    DegradationOverviewResponse `json:"data"`
	}
	require.NoError(t, common.Unmarshal(wUser.Body.Bytes(), &userResp))
	pUser := userResp.Data.Channels[0].Models[0].Probes[0]
	s1User := pUser.Slots[DegradationTimelineSlots-3]
	assert.Zero(t, s1User.ID)
	assert.Equal(t, "", s1User.Detail)
	assert.Equal(t, 0, s1User.ReasoningTokens)

	// Test GetDegradationLogs with log_id query param
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/degradation/logs?log_id=%d", log2.ID), nil)
	GetDegradationLogs(c)
	require.Equal(t, http.StatusOK, w.Code)
	var logResp struct {
		Success bool `json:"success"`
		Data    struct {
			Items []*model.DegradationCheckLog `json:"items"`
			Total int                          `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &logResp))
	require.True(t, logResp.Success)
	assert.Equal(t, 1, logResp.Data.Total)
	require.Len(t, logResp.Data.Items, 1)
	assert.Equal(t, log2.ID, logResp.Data.Items[0].ID)
	assert.Equal(t, "run 2 mismatch", logResp.Data.Items[0].Detail)

	// Log query with log_id must respect channel_id and model_name filters when supplied
	wMismatchedCh := httptest.NewRecorder()
	cMismatchedCh, _ := gin.CreateTestContext(wMismatchedCh)
	cMismatchedCh.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/degradation/logs?log_id=%d&channel_id=99999", log2.ID), nil)
	GetDegradationLogs(cMismatchedCh)
	require.Equal(t, http.StatusOK, wMismatchedCh.Code)
	var logRespMismatchedCh struct {
		Success bool `json:"success"`
		Data    struct {
			Items []*model.DegradationCheckLog `json:"items"`
			Total int                          `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(wMismatchedCh.Body.Bytes(), &logRespMismatchedCh))
	assert.Equal(t, 0, logRespMismatchedCh.Data.Total)
	assert.Empty(t, logRespMismatchedCh.Data.Items)

	wMismatchedModel := httptest.NewRecorder()
	cMismatchedModel, _ := gin.CreateTestContext(wMismatchedModel)
	cMismatchedModel.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/degradation/logs?log_id=%d&model_name=non-existent-model", log2.ID), nil)
	GetDegradationLogs(cMismatchedModel)
	require.Equal(t, http.StatusOK, wMismatchedModel.Code)
	var logRespMismatchedModel struct {
		Success bool `json:"success"`
		Data    struct {
			Items []*model.DegradationCheckLog `json:"items"`
			Total int                          `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(wMismatchedModel.Body.Bytes(), &logRespMismatchedModel))
	assert.Equal(t, 0, logRespMismatchedModel.Data.Total)
	assert.Empty(t, logRespMismatchedModel.Data.Items)

	wMismatchedStatus := httptest.NewRecorder()
	cMismatchedStatus, _ := gin.CreateTestContext(wMismatchedStatus)
	cMismatchedStatus.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/degradation/logs?log_id=%d&status=%d", log2.ID, model.DegradationStatusPassed), nil)
	GetDegradationLogs(cMismatchedStatus)
	require.Equal(t, http.StatusOK, wMismatchedStatus.Code)
	var logRespMismatchedStatus struct {
		Success bool `json:"success"`
		Data    struct {
			Items []*model.DegradationCheckLog `json:"items"`
			Total int                          `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(wMismatchedStatus.Body.Bytes(), &logRespMismatchedStatus))
	assert.Equal(t, 0, logRespMismatchedStatus.Data.Total)
	assert.Empty(t, logRespMismatchedStatus.Data.Items)
}

func TestDegradationOverviewModelStatsStayConsistentWithHistoricalSlots(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupDegradationOverviewTest(t,
		`[{"channel_id":98007,"models":["m1","m2"]}]`,
		`[{"id":"p1","name":"Probe 1"},{"id":"p2","name":"Probe 2"}]`,
	)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 98007, Name: "test-historical", Models: "m1,m2", Status: common.ChannelStatusEnabled}).Error)

	now := time.Now()
	require.NoError(t, model.RecordDegradationLog(&model.DegradationCheckLog{
		ChannelId: 98007, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusPassed,
		LatencyMs: 200, CreatedAt: now.Add(-30 * time.Hour),
	}))
	require.NoError(t, model.RecordDegradationLog(&model.DegradationCheckLog{
		ChannelId: 98007, ModelName: "m1", ProbeId: "p2", Status: model.DegradationStatusMismatched,
		LatencyMs: 400, CreatedAt: now.Add(-26 * time.Hour),
	}))
	require.NoError(t, model.RecordDegradationLog(&model.DegradationCheckLog{
		ChannelId: 98007, ModelName: "m2", ProbeId: "p1", Status: model.DegradationStatusError,
		LatencyMs: 600, CreatedAt: now.Add(-28 * time.Hour),
	}))

	overview := getDegradationOverviewForTest(t)
	assert.Equal(t, 3, overview.Stats.TotalExecutions)
	assert.InDelta(t, 33.333, overview.Stats.PassRate, 0.01)
	assert.Equal(t, 1, overview.Stats.MismatchCount)
	assert.Equal(t, 1, overview.Stats.ErrorCount)
	require.Len(t, overview.Channels, 1)
	require.Len(t, overview.Channels[0].Models, 2)
	m := overview.Channels[0].Models[0]
	assert.Equal(t, int64(2), m.TotalExecutions)
	assert.Equal(t, 50.0, m.PassRate)
	assert.Equal(t, 300, m.AvgLatencyMs)
	require.Len(t, m.Probes, 2)
	assert.Equal(t, int64(1), m.Probes[0].TotalExecutions)
	assert.Equal(t, 100.0, m.Probes[0].PassRate)
	assert.Equal(t, int64(1), m.Probes[1].TotalExecutions)
	assert.Equal(t, 0.0, m.Probes[1].PassRate)

	// Once a within-24h execution exists on m1/p1, both global 24h stats and m1's
	// stats strictly use the 24h window without mixing in >24h rows from p2 or m2.
	require.NoError(t, model.RecordDegradationLog(&model.DegradationCheckLog{
		ChannelId: 98007, ModelName: "m1", ProbeId: "p1", Status: model.DegradationStatusPassed,
		LatencyMs: 100, CreatedAt: now.Add(-1 * time.Hour),
	}))
	overview = getDegradationOverviewForTest(t)
	assert.Equal(t, 1, overview.Stats.TotalExecutions)
	assert.Equal(t, 100.0, overview.Stats.PassRate)
	assert.Equal(t, 0, overview.Stats.MismatchCount)
	assert.Equal(t, 0, overview.Stats.ErrorCount)
	m = overview.Channels[0].Models[0]
	assert.Equal(t, int64(1), m.TotalExecutions)
	assert.Equal(t, 100.0, m.PassRate)
	assert.Equal(t, 100, m.AvgLatencyMs)
	assert.Equal(t, int64(1), m.Probes[0].TotalExecutions)
	assert.Equal(t, 100.0, m.Probes[0].PassRate)
	assert.Equal(t, int64(0), m.Probes[1].TotalExecutions)

	m2 := overview.Channels[0].Models[1]
	assert.Equal(t, int64(0), m2.TotalExecutions)
	assert.Equal(t, 100.0, m2.PassRate)
	assert.Equal(t, int64(0), m2.Probes[0].TotalExecutions)
}
