package model

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDegradationCheckLogCRUD(t *testing.T) {
	if DB == nil {
		t.Skip("DB not initialized in test environment")
	}

	_ = DB.AutoMigrate(&DegradationCheckLog{})

	log := &DegradationCheckLog{
		ChannelId:       999,
		ChannelName:     "Test Channel",
		ModelName:       "test-model",
		ProbeId:         "probe_test",
		ProbeName:       "Test Probe",
		Status:          DegradationStatusPassed,
		LatencyMs:       150,
		TokenCount:      20,
		ReasoningTokens: 0,
		Detail:          "",
		CreatedAt:       time.Now(),
	}

	err := RecordDegradationLog(log)
	require.NoError(t, err)
	assert.Positive(t, log.ID)

	logs, total, err := GetDegradationLogsPaged(999, "test-model", 0, 1, 10)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, total, int64(1))
	assert.NotEmpty(t, logs)

	// Clean up
	DB.Delete(log)
}

func TestDegradationLogColumnTruncation(t *testing.T) {
	if DB == nil {
		t.Skip("DB not initialized in test environment")
	}

	_ = DB.AutoMigrate(&DegradationCheckLog{})
	long := strings.Repeat("渠道", 100)       // 200 rune，超出 varchar(128)
	longDetail := strings.Repeat("详情", 300) // 600 rune，超出 varchar(512)
	log := &DegradationCheckLog{
		ChannelId:   995,
		ChannelName: long,
		ModelName:   long,
		ProbeId:     strings.Repeat("p", 80),
		ProbeName:   long,
		Detail:      longDetail,
		Status:      DegradationStatusPassed,
	}

	require.NoError(t, RecordDegradationLog(log))

	var stored DegradationCheckLog
	require.NoError(t, DB.Where("channel_id = ?", 995).First(&stored).Error)
	assert.Len(t, []rune(stored.ChannelName), 128)
	assert.Equal(t, long, stored.ModelName)
	logs, total, err := GetDegradationLogsPaged(995, long, 0, 1, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	assert.Len(t, logs, 1)
	assert.Len(t, []rune(stored.ProbeId), 64)
	assert.Len(t, []rune(stored.ProbeName), 128)
	assert.Len(t, []rune(stored.Detail), 512)

	// Clean up
	DB.Where("channel_id = ?", 995).Delete(&DegradationCheckLog{})
}

func TestGetDegradationLogStatsSince(t *testing.T) {
	if DB == nil {
		t.Skip("DB not initialized in test environment")
	}

	_ = DB.AutoMigrate(&DegradationCheckLog{})
	base := time.Now().Add(-time.Hour)

	rows := []DegradationCheckLog{
		{ChannelId: 993, ModelName: "m1", ProbeId: "p1", Status: DegradationStatusPassed, LatencyMs: 100, CreatedAt: base},
		{ChannelId: 993, ModelName: "m1", ProbeId: "p1", Status: DegradationStatusPassed, LatencyMs: 300, CreatedAt: base},
		{ChannelId: 993, ModelName: "m1", ProbeId: "p1", Status: DegradationStatusMismatched, LatencyMs: 400, CreatedAt: base},
		{ChannelId: 993, ModelName: "m1", ProbeId: "p2", Status: DegradationStatusTimeout, LatencyMs: 5000, CreatedAt: base},
		// Outside the window must be excluded from aggregation.
		{ChannelId: 993, ModelName: "m1", ProbeId: "p1", Status: DegradationStatusPassed, LatencyMs: 9999, CreatedAt: base.Add(-25 * time.Hour)},
	}
	require.NoError(t, DB.Create(&rows).Error)

	stats, err := GetDegradationLogStatsSince(base.Add(-time.Minute))
	require.NoError(t, err)

	type statKey struct {
		channelID int
		model     string
		probe     string
		status    int
	}
	byKey := make(map[statKey]DegradationLogStatRow)
	for _, s := range stats {
		byKey[statKey{s.ChannelId, s.ModelName, s.ProbeId, s.Status}] = s
	}

	assert.Equal(t, int64(2), byKey[statKey{993, "m1", "p1", DegradationStatusPassed}].LogCount)
	assert.Equal(t, int64(400), byKey[statKey{993, "m1", "p1", DegradationStatusPassed}].LatencySum)
	assert.Equal(t, int64(1), byKey[statKey{993, "m1", "p1", DegradationStatusMismatched}].LogCount)
	assert.Equal(t, int64(1), byKey[statKey{993, "m1", "p2", DegradationStatusTimeout}].LogCount)
	assert.NotContains(t, byKey, statKey{993, "m1", "p1", DegradationStatusError})

	// Clean up
	DB.Where("channel_id = ?", 993).Delete(&DegradationCheckLog{})
}

func TestDegradationLogIdentityMatchingIsCaseSensitive(t *testing.T) {
	if DB == nil {
		t.Skip("DB not initialized in test environment")
	}

	_ = DB.AutoMigrate(&DegradationCheckLog{})
	base := time.Now().Add(-time.Hour)
	rows := []DegradationCheckLog{
		{ChannelId: 996, ModelName: "Foo", ProbeId: "P1", Status: DegradationStatusPassed, LatencyMs: 100, CreatedAt: base},
		{ChannelId: 996, ModelName: "foo", ProbeId: "p1", Status: DegradationStatusError, LatencyMs: 200, CreatedAt: base.Add(time.Minute)},
	}
	require.NoError(t, DB.Create(&rows).Error)

	stats, err := GetDegradationLogStatsSince(base.Add(-time.Minute))
	require.NoError(t, err)
	assert.Len(t, stats, 2)

	recent, err := GetDegradationRecentLogsByTarget([]DegradationTargetKey{
		{ChannelId: 996, ModelName: "Foo", ProbeId: "P1"},
		{ChannelId: 996, ModelName: "foo", ProbeId: "p1"},
	}, 60)
	require.NoError(t, err)
	assert.Len(t, recent[DegradationTargetKey{ChannelId: 996, ModelName: "Foo", ProbeId: "P1"}], 1)
	assert.Len(t, recent[DegradationTargetKey{ChannelId: 996, ModelName: "foo", ProbeId: "p1"}], 1)

	_, total, err := GetDegradationLogsPaged(996, "Foo", 0, 1, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	_, total, err = GetDegradationLogsPaged(996, "foo", 0, 1, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)

	DB.Where("channel_id = ?", 996).Delete(&DegradationCheckLog{})
}

func TestGetDegradationRecentLogsByTargetDeduplication(t *testing.T) {
	if DB == nil {
		t.Skip("DB not initialized in test environment")
	}

	_ = DB.AutoMigrate(&DegradationCheckLog{})
	base := time.Now().Add(-10 * time.Minute)

	rows := []DegradationCheckLog{
		{ChannelId: 993, ModelName: "m1", ProbeId: "p1", Status: DegradationStatusPassed, CreatedAt: base},
		{ChannelId: 993, ModelName: "m1", ProbeId: "p1", Status: DegradationStatusPassed, CreatedAt: base.Add(time.Minute)},
	}
	require.NoError(t, DB.Create(&rows).Error)

	targetKey := DegradationTargetKey{ChannelId: 993, ModelName: "m1", ProbeId: "p1"}
	// Passing duplicated targetKey in targets slice
	targetsWithDuplicates := []DegradationTargetKey{targetKey, targetKey, targetKey}

	result, err := GetDegradationRecentLogsByTarget(targetsWithDuplicates, 60)
	require.NoError(t, err)
	require.Len(t, result[targetKey], 2)

	// Ensure a target with zero logs or another channel is not starved and
	// satisfied targets are pruned from subsequent batch queries.
	otherChannel := DegradationCheckLog{
		ChannelId: 994, ModelName: "m2", ProbeId: "p1", Status: DegradationStatusMismatched, CreatedAt: base.Add(-time.Hour),
	}
	require.NoError(t, DB.Create(&otherChannel).Error)
	multiResult, err := GetDegradationRecentLogsByTarget([]DegradationTargetKey{
		targetKey,
		{ChannelId: 993, ModelName: "unexecuted-model", ProbeId: "p1"},
		{ChannelId: 994, ModelName: "m2", ProbeId: "p1"},
	}, 1)
	require.NoError(t, err)
	assert.Len(t, multiResult[targetKey], 1)
	assert.Empty(t, multiResult[DegradationTargetKey{ChannelId: 993, ModelName: "unexecuted-model", ProbeId: "p1"}])
	assert.Len(t, multiResult[DegradationTargetKey{ChannelId: 994, ModelName: "m2", ProbeId: "p1"}], 1)

	// Clean up
	DB.Where("channel_id IN ?", []int{993, 994}).Delete(&DegradationCheckLog{})
}
