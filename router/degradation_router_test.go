package router

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/degradation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupDegradationRouterTest(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	setupRelayRouterTestDB(t)
	db := model.DB
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(
		&model.User{}, &model.Channel{}, &model.CasbinRule{}, &model.AuthzRole{},
		&model.SystemTask{}, &model.SystemTaskLock{}, &model.DegradationCheckLog{},
		&model.UserAccessToken{}, &model.AuditLog{}, &model.QuotaData{}, &model.PerfMetric{},
	))
	previousMaster, previousRateLimit := common.IsMasterNode, common.GlobalApiRateLimitEnable
	common.IsMasterNode, common.GlobalApiRateLimitEnable = true, false
	t.Cleanup(func() {
		common.IsMasterNode, common.GlobalApiRateLimitEnable = previousMaster, previousRateLimit
	})
	require.NoError(t, authz.Init(db))

	previousSetting := degradation_setting.GetDegradationSetting()
	previousProbes, err := common.Marshal(previousSetting.Probes)
	require.NoError(t, err)
	previousTargets, err := common.Marshal(previousSetting.Targets)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
			"degradation_setting.enabled":              strconv.FormatBool(previousSetting.Enabled),
			"degradation_setting.probes":               string(previousProbes),
			"degradation_setting.targets":              string(previousTargets),
			"degradation_setting.public_mask_topology": strconv.FormatBool(previousSetting.PublicMaskTopology),
		}))
	})
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"degradation_setting.enabled":              "true",
		"degradation_setting.probes":               `[{"id":"probe","name":"Probe","prompt":"Answer OK","keywords":["OK"],"match_rule":"any","max_tokens":10}]`,
		"degradation_setting.targets":              `[{"channel_id":1,"models":["test-model"]}]`,
		"degradation_setting.public_mask_topology": "true",
	}))
	common.OptionMapRWMutex.Lock()
	previousNav, hadNav := common.OptionMap["HeaderNavModules"]
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	common.OptionMap["HeaderNavModules"] = `{"rankings":{"enabled":true,"userLeaderboardEnabled":true,"requireAuth":true},"modelStatus":{"enabled":true},"degradationCheck":{"enabled":true}}`
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if hadNav {
			common.OptionMap["HeaderNavModules"] = previousNav
		} else {
			delete(common.OptionMap, "HeaderNavModules")
		}
	})
	require.NoError(t, db.Create(&model.Channel{Id: 1, Name: "Test Channel", Models: "test-model", Status: common.ChannelStatusEnabled}).Error)
	require.NoError(t, model.RecordDegradationLog(&model.DegradationCheckLog{
		CreatedAt: time.Now(), ChannelId: 1, ChannelName: "Test Channel",
		ModelName: "test-model", ProbeId: "probe", ProbeName: "Probe",
		Status: model.DegradationStatusPassed, Detail: "private probe detail",
	}))
	controller.RefreshDegradationOverviewCache()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	// Authorization tests do not exercise asynchronous audit persistence.
	engine.Use(func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyAuditLogged, true)
		c.Next()
	})
	SetApiRouter(engine)
	return engine, db
}

func createDegradationAccessToken(t *testing.T, userID int, scopes ...string) string {
	t.Helper()
	suffix, err := common.GenerateRandomCharsKey(43)
	require.NoError(t, err)
	raw := model.AccessTokenPrefix + suffix
	token := model.UserAccessToken{Name: "degradation-test", TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
	require.NoError(t, token.SetScopes(scopes))
	require.NoError(t, model.CreateUserAccessToken(userID, &token, service.AccessTokenMaxPerUser))
	return raw
}

func TestDegradationRoutesEnforceChannelPermissions(t *testing.T) {
	for _, route := range []struct {
		name       string
		method     string
		path       string
		body       string
		permission authz.Permission
	}{
		{name: "logs", method: http.MethodGet, path: "/api/degradation/logs", permission: authz.ChannelRead},
		{name: "full run", method: http.MethodPost, path: "/api/degradation/run", permission: authz.ChannelOperate},
		{name: "target run", method: http.MethodPost, path: "/api/degradation/run-target", body: `{"channel_id":1,"model_name":"test-model"}`, permission: authz.ChannelOperate},
	} {
		for _, test := range []struct {
			name         string
			role         int
			revoked      bool
			missingScope bool
			wantStatus   int
		}{
			{name: "authorized admin", role: common.RoleAdminUser, wantStatus: http.StatusOK},
			{name: "revoked admin", role: common.RoleAdminUser, revoked: true, wantStatus: http.StatusForbidden},
			{name: "regular user", role: common.RoleCommonUser, wantStatus: http.StatusForbidden},
			{name: "root bypass", role: common.RoleRootUser, revoked: true, wantStatus: http.StatusOK},
			{name: "admin missing scope", role: common.RoleAdminUser, missingScope: true, wantStatus: http.StatusForbidden},
			{name: "root missing scope", role: common.RoleRootUser, missingScope: true, wantStatus: http.StatusForbidden},
		} {
			t.Run(route.name+"/"+test.name, func(t *testing.T) {
				engine, db := setupDegradationRouterTest(t)
				user := &model.User{
					Username: "degradation-user", Password: "unused-password-hash", Role: test.role,
					Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1,
				}
				require.NoError(t, db.Create(user).Error)
				scope := service.AccessTokenScopeOf(route.permission)
				if test.missingScope {
					scope = "profile:read"
				}
				token := createDegradationAccessToken(t, user.Id, scope)
				if test.revoked {
					require.NoError(t, authz.SetUserPermissions(user.Id, authz.PermissionsMap{
						route.permission.Resource: {route.permission.Action: false},
					}))
				}
				require.Equal(t, test.role == common.RoleRootUser || (test.role == common.RoleAdminUser && !test.revoked), authz.Can(user.Id, test.role, route.permission))

				request := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
				request.Header.Set("Authorization", "Bearer "+token)
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, request)

				assert.Equal(t, test.wantStatus, response.Code)
				if test.missingScope {
					assert.Contains(t, response.Body.String(), "ACCESS_TOKEN_SCOPE_DENIED")
				}
				var body struct {
					Success bool `json:"success"`
				}
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
				assert.Equal(t, test.wantStatus == http.StatusOK, body.Success)
				var taskCount int64
				require.NoError(t, db.Model(&model.SystemTask{}).Count(&taskCount).Error)
				if route.method == http.MethodPost && test.wantStatus == http.StatusOK {
					assert.EqualValues(t, 1, taskCount)
				} else {
					assert.Zero(t, taskCount)
				}
				if route.method == http.MethodGet && test.wantStatus == http.StatusOK {
					assert.Contains(t, response.Body.String(), "private probe detail")
				} else {
					assert.NotContains(t, response.Body.String(), "private probe detail")
				}
			})
		}
	}
}

func TestStatusAndRankingRoutesWithAccessTokens(t *testing.T) {
	for _, path := range []string{"/api/degradation/overview", "/api/model-status", "/api/rankings/users"} {
		for _, tc := range []struct {
			name, scope string
			role        int
			legacy      bool
			retired     bool
			wantDetails bool
		}{
			{name: "guest"},
			{name: "member", role: common.RoleCommonUser, scope: "profile:read"},
			{name: "admin limited token", role: common.RoleAdminUser, scope: "profile:read"},
			{name: "root limited token", role: common.RoleRootUser, scope: "profile:read"},
			{name: "admin channel read", role: common.RoleAdminUser, scope: service.AccessTokenScopeOf(authz.ChannelRead), wantDetails: true},
			{name: "legacy admin", role: common.RoleAdminUser, legacy: true, wantDetails: true},
			{name: "retired legacy admin", role: common.RoleAdminUser, legacy: true, retired: true},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				engine, db := setupDegradationRouterTest(t)
				request := httptest.NewRequest(http.MethodGet, path, nil)
				if tc.role != 0 {
					user := model.User{Username: "status-user", Role: tc.role, Group: "default", Status: common.UserStatusEnabled, AuthVersion: 1}
					if tc.legacy {
						user.SetAccessToken("degradation-legacy-token")
						require.NoError(t, db.AutoMigrate(&model.Option{}))
						if tc.retired {
							require.NoError(t, db.Create(&model.Option{Key: "LegacyAccessTokenRetireAt", Value: strconv.FormatInt(time.Now().Unix()-1, 10)}).Error)
						}
						require.NoError(t, model.EnsureLegacyAccessTokenRetireAt(time.Now().Unix()))
					}
					require.NoError(t, db.Create(&user).Error)
					if tc.legacy {
						request.Header.Set("Authorization", "Bearer "+user.GetAccessToken())
					} else {
						request.Header.Set("Authorization", "Bearer "+createDegradationAccessToken(t, user.Id, tc.scope))
					}
				}
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, request)
				if tc.role == 0 || tc.retired {
					assert.Equal(t, http.StatusUnauthorized, response.Code)
					assert.NotContains(t, response.Body.String(), "private probe detail")
					if tc.retired {
						assert.Contains(t, response.Body.String(), "ACCESS_TOKEN_LEGACY_RETIRED")
					}
					return
				}
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				var body struct {
					Success bool `json:"success"`
				}
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
				assert.True(t, body.Success, response.Body.String())
				if path == "/api/degradation/overview" && tc.wantDetails {
					assert.Contains(t, response.Body.String(), "private probe detail")
				} else {
					assert.NotContains(t, response.Body.String(), "private probe detail")
				}
			})
		}
	}
}
