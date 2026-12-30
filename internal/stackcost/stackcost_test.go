package stackcost_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/stackcost"
	"github.com/parable-work/superschematic/internal/topology"
)

func TestEstimateEnvironmentCalculatesRunRateAcrossPeriods(t *testing.T) {
	env := topology.EnvironmentSummary{
		Name:   "Production",
		Target: "gcp",
		Region: "us-central1",
		Resources: []topology.ResourceSpec{
			{
				Name:          "api",
				Kind:          "server",
				Platform:      "gcp",
				MinInstances:  2,
				MaxInstances:  10,
				CpuMillicores: 2000,
				MemoryMib:     2048,
			},
			{
				Name:             "app-db",
				Kind:             "database",
				Platform:         "gcp",
				Tier:             "db-custom-2-7680",
				DiskGib:          100,
				HighAvailability: true,
			},
			{
				Name:     "shared-db",
				Kind:     "database",
				Platform: "gcp",
				Existing: true,
			},
		},
	}

	est := stackcost.EstimateEnvironment("app-stack", env, stackcost.DefaultRateCard())
	assert.Equal(t, "USD", est.Currency)
	assert.Empty(t, est.Unpriced)
	require.Len(t, est.Items, 3)

	// Baseline (minInstances) > 0, and autoscaling max > min.
	assert.Greater(t, est.HourlyUsd, 0.5)
	assert.InDelta(t, est.HourlyUsd*24.0, est.DailyUsd, 0.05)
	assert.InDelta(t, est.HourlyUsd*730.0, est.MonthlyUsd, 0.5)
	assert.InDelta(t, est.HourlyUsd*8760.0, est.YearlyUsd, 5.0)
	assert.Greater(t, est.MaxMonthlyUsd, est.MinMonthlyUsd)

	// Existing shared database contributes $0.
	assert.Equal(t, 0.0, est.Items[2].HourlyUsd)
	assert.True(t, est.Items[2].Priced)
}

func TestEstimateEnvironmentFlagsUnpricedDatabaseTier(t *testing.T) {
	env := topology.EnvironmentSummary{
		Name:   "Staging",
		Target: "gke",
		Resources: []topology.ResourceSpec{
			{
				Name:     "custom-db",
				Kind:     "database",
				Platform: "gke",
				Tier:     "mystery-tier-9000",
			},
		},
	}
	est := stackcost.EstimateEnvironment("demo-stack", env, stackcost.DefaultRateCard())
	assert.Equal(t, []string{"custom-db"}, est.Unpriced)
	assert.Equal(t, 0.0, est.HourlyUsd)
}
