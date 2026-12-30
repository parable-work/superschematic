// Package stackcost estimates declared steady-state infrastructure run-rates
// from a repository topology's resolved ResourceSpecs and a configurable SKU
// rate card. Estimates are deterministic and require no cloud credentials.
package stackcost

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/topology"
)

const (
	HoursPerDay   = 24.0
	HoursPerMonth = 730.0
	HoursPerYear  = 8760.0
)

// RateCard holds unit hourly/monthly USD prices per target and SKU.
// Operators can override any rate by supplying a custom JSON rate card file.
type RateCard struct {
	Currency string `json:"currency"`

	// Container compute hourly rates per vCPU and per GiB RAM, keyed by platform/target ("gke", "gcp", "default").
	ComputeVcpuHourly map[string]float64 `json:"computeVcpuHourly"`
	ComputeGibHourly  map[string]float64 `json:"computeGibHourly"`

	// Managed SQL hourly rates per vCPU, per GiB RAM, and per GiB SSD monthly storage.
	SqlVcpuHourly     float64            `json:"sqlVcpuHourly"`
	SqlGibHourly      float64            `json:"sqlGibHourly"`
	SqlDiskGibMonthly float64            `json:"sqlDiskGibMonthly"`
	SqlTierHourly     map[string]float64 `json:"sqlTierHourly"`

	// Managed in-memory store (Valkey/Redis) hourly rates per node type.
	MemoryStoreNodeHourly map[string]float64 `json:"memoryStoreNodeHourly"`

	// Fixed monthly platform baselines for edge sites or buckets (0 if usage-billed only).
	SiteMonthly   map[string]float64 `json:"siteMonthly"`
	BucketMonthly map[string]float64 `json:"bucketMonthly"`
}

// DefaultRateCard returns reference US-region on-demand list-price unit rates (USD).
func DefaultRateCard() RateCard {
	return RateCard{
		Currency: "USD",
		ComputeVcpuHourly: map[string]float64{
			"gke":     0.0445, // GKE Autopilot/Standard blended vCPU-hr
			"gcp":     0.0864, // Cloud Run always-allocated vCPU-hr ($0.000024/s)
			"default": 0.0500,
		},
		ComputeGibHourly: map[string]float64{
			"gke":     0.0049, // GKE blended GiB-hr
			"gcp":     0.0090, // Cloud Run always-allocated GiB-hr ($0.0000025/s)
			"default": 0.0055,
		},
		SqlVcpuHourly:     0.0413,
		SqlGibHourly:      0.0070,
		SqlDiskGibMonthly: 0.17,
		SqlTierHourly: map[string]float64{
			"db-f1-micro":      0.0150,
			"db-g1-small":      0.0500,
			"db-n1-standard-1": 0.0965,
			"db-n1-standard-2": 0.1930,
			"db-n1-standard-4": 0.3860,
			"db-n1-standard-8": 0.7720,
		},
		MemoryStoreNodeHourly: map[string]float64{
			"SHARED_CORE_NANO": 0.025,
			"STANDARD_SMALL":   0.095,
			"HIGHMEM_MEDIUM":   0.240,
			"HIGHMEM_XLARGE":   0.960,
			"default":          0.095,
		},
		SiteMonthly:   map[string]float64{},
		BucketMonthly: map[string]float64{},
	}
}

// LoadRateCard loads a JSON rate card file and merges non-zero overrides onto DefaultRateCard.
func LoadRateCard(path string) (RateCard, error) {
	rc := DefaultRateCard()
	raw, err := os.ReadFile(path)
	if err != nil {
		return rc, fmt.Errorf("read rate card %s: %w", path, err)
	}
	var custom RateCard
	if err := json.Unmarshal(raw, &custom); err != nil {
		return rc, fmt.Errorf("parse rate card %s: %w", path, err)
	}
	if custom.Currency != "" {
		rc.Currency = custom.Currency
	}
	for k, v := range custom.ComputeVcpuHourly {
		rc.ComputeVcpuHourly[k] = v
	}
	for k, v := range custom.ComputeGibHourly {
		rc.ComputeGibHourly[k] = v
	}
	if custom.SqlVcpuHourly > 0 {
		rc.SqlVcpuHourly = custom.SqlVcpuHourly
	}
	if custom.SqlGibHourly > 0 {
		rc.SqlGibHourly = custom.SqlGibHourly
	}
	if custom.SqlDiskGibMonthly > 0 {
		rc.SqlDiskGibMonthly = custom.SqlDiskGibMonthly
	}
	for k, v := range custom.SqlTierHourly {
		rc.SqlTierHourly[k] = v
	}
	for k, v := range custom.MemoryStoreNodeHourly {
		rc.MemoryStoreNodeHourly[k] = v
	}
	for k, v := range custom.SiteMonthly {
		rc.SiteMonthly[k] = v
	}
	for k, v := range custom.BucketMonthly {
		rc.BucketMonthly[k] = v
	}
	return rc, nil
}

// ItemEstimate holds the declared run-rate breakdown for one deployable resource.
type ItemEstimate struct {
	Name       string  `json:"name"`
	Kind       string  `json:"kind"`
	Platform   string  `json:"platform,omitempty"`
	HourlyUsd  float64 `json:"hourlyUsd"`
	DailyUsd   float64 `json:"dailyUsd"`
	MonthlyUsd float64 `json:"monthlyUsd"`
	YearlyUsd  float64 `json:"yearlyUsd"`
	MinHourly  float64 `json:"minHourlyUsd,omitempty"`
	MaxHourly  float64 `json:"maxHourlyUsd,omitempty"`
	Basis      string  `json:"basis"`
	Priced     bool    `json:"priced"`
}

// EnvironmentEstimate holds declared run-rate totals for one stack environment.
type EnvironmentEstimate struct {
	Stack         string         `json:"stack"`
	Environment   string         `json:"environment"`
	Target        string         `json:"target,omitempty"`
	Region        string         `json:"region,omitempty"`
	Local         bool           `json:"local,omitempty"`
	Currency      string         `json:"currency"`
	HourlyUsd     float64        `json:"hourlyUsd"`
	DailyUsd      float64        `json:"dailyUsd"`
	MonthlyUsd    float64        `json:"monthlyUsd"`
	YearlyUsd     float64        `json:"yearlyUsd"`
	MinMonthlyUsd float64        `json:"minMonthlyUsd"`
	MaxMonthlyUsd float64        `json:"maxMonthlyUsd"`
	Items         []ItemEstimate `json:"items,omitempty"`
	Unpriced      []string       `json:"unpriced,omitempty"`
}

// EstimateEnvironment calculates the steady-state run-rate for one environment.
func EstimateEnvironment(stackName string, env topology.EnvironmentSummary, rc RateCard) EnvironmentEstimate {
	out := EnvironmentEstimate{
		Stack:       stackName,
		Environment: env.Name,
		Target:      env.Target,
		Region:      env.Region,
		Local:       env.Local,
		Currency:    rc.Currency,
	}
	if out.Currency == "" {
		out.Currency = "USD"
	}
	if env.Local {
		return out
	}

	var sumHourly, sumMinHourly, sumMaxHourly float64
	for _, res := range env.Resources {
		item := estimateResource(res, env.Target, rc)
		out.Items = append(out.Items, item)
		if !item.Priced && !res.Disabled && !res.Existing {
			out.Unpriced = append(out.Unpriced, res.Name)
		}
		sumHourly += item.HourlyUsd
		if item.MinHourly > 0 || item.MaxHourly > 0 {
			sumMinHourly += item.MinHourly
			sumMaxHourly += item.MaxHourly
		} else {
			sumMinHourly += item.HourlyUsd
			sumMaxHourly += item.HourlyUsd
		}
	}

	out.HourlyUsd = round4(sumHourly)
	out.DailyUsd = round2(sumHourly * HoursPerDay)
	out.MonthlyUsd = round2(sumHourly * HoursPerMonth)
	out.YearlyUsd = round2(sumHourly * HoursPerYear)
	out.MinMonthlyUsd = round2(sumMinHourly * HoursPerMonth)
	out.MaxMonthlyUsd = round2(sumMaxHourly * HoursPerMonth)
	return out
}

func estimateResource(res topology.ResourceSpec, envTarget string, rc RateCard) ItemEstimate {
	platform := res.Platform
	if platform == "" {
		platform = envTarget
	}
	if res.Disabled {
		return ItemEstimate{
			Name:     res.Name,
			Kind:     res.Kind,
			Platform: platform,
			Basis:    "disabled",
			Priced:   true,
		}
	}
	if res.Existing {
		return ItemEstimate{
			Name:     res.Name,
			Kind:     res.Kind,
			Platform: platform,
			Basis:    "existing shared resource (excluded)",
			Priced:   true,
		}
	}

	switch res.Kind {
	case "server", "app", "worker", "deriver":
		return estimateCompute(res, platform, rc)
	case "job":
		return ItemEstimate{
			Name:     res.Name,
			Kind:     res.Kind,
			Platform: platform,
			Basis:    fmt.Sprintf("scheduled job (%s, billed per run)", nonEmpty(res.Schedule, "on-demand")),
			Priced:   true,
		}
	case "database":
		return estimateDatabase(res, platform, rc)
	case "memoryStore":
		return estimateMemoryStore(res, platform, rc)
	case "bucket":
		monthly := rc.BucketMonthly[platform]
		hourly := monthly / HoursPerMonth
		return ItemEstimate{
			Name:       res.Name,
			Kind:       res.Kind,
			Platform:   platform,
			HourlyUsd:  round4(hourly),
			DailyUsd:   round2(hourly * HoursPerDay),
			MonthlyUsd: round2(monthly),
			YearlyUsd:  round2(monthly * 12.0),
			Basis:      "object storage (usage-billed)",
			Priced:     true,
		}
	case "site":
		monthly := rc.SiteMonthly[platform]
		hourly := monthly / HoursPerMonth
		return ItemEstimate{
			Name:       res.Name,
			Kind:       res.Kind,
			Platform:   platform,
			HourlyUsd:  round4(hourly),
			DailyUsd:   round2(hourly * HoursPerDay),
			MonthlyUsd: round2(monthly),
			YearlyUsd:  round2(monthly * 12.0),
			Basis:      "static edge site",
			Priced:     true,
		}
	default:
		return ItemEstimate{
			Name:     res.Name,
			Kind:     res.Kind,
			Platform: platform,
			Basis:    "unknown resource kind",
			Priced:   false,
		}
	}
}

func estimateCompute(res topology.ResourceSpec, platform string, rc RateCard) ItemEstimate {
	vcpuRate, ok := rc.ComputeVcpuHourly[platform]
	if !ok {
		vcpuRate = rc.ComputeVcpuHourly["default"]
	}
	gibRate, ok := rc.ComputeGibHourly[platform]
	if !ok {
		gibRate = rc.ComputeGibHourly["default"]
	}
	cpuCores := float64(res.CpuMillicores) / 1000.0
	if cpuCores <= 0 {
		cpuCores = 0.5 // sensible container default when omitted
	}
	memGib := float64(res.MemoryMib) / 1024.0
	if memGib <= 0 {
		memGib = 0.5
	}
	minInst := res.MinInstances
	if minInst <= 0 {
		minInst = 1
	}
	maxInst := res.MaxInstances
	if maxInst < minInst {
		maxInst = minInst
	}

	perInstance := cpuCores*vcpuRate + memGib*gibRate
	minHourly := perInstance * float64(minInst)
	maxHourly := perInstance * float64(maxInst)
	basis := fmt.Sprintf("%dx %.2g vCPU / %.2g GiB (%s)", minInst, cpuCores, memGib, platform)
	if maxInst > minInst {
		basis = fmt.Sprintf("%d-%dx %.2g vCPU / %.2g GiB (%s)", minInst, maxInst, cpuCores, memGib, platform)
	}
	return ItemEstimate{
		Name:       res.Name,
		Kind:       res.Kind,
		Platform:   platform,
		HourlyUsd:  round4(minHourly),
		DailyUsd:   round2(minHourly * HoursPerDay),
		MonthlyUsd: round2(minHourly * HoursPerMonth),
		YearlyUsd:  round2(minHourly * HoursPerYear),
		MinHourly:  round4(minHourly),
		MaxHourly:  round4(maxHourly),
		Basis:      basis,
		Priced:     true,
	}
}

func estimateDatabase(res topology.ResourceSpec, platform string, rc RateCard) ItemEstimate {
	hourly := 0.0
	priced := false
	tier := strings.TrimSpace(res.Tier)

	if tier != "" {
		if rate, ok := rc.SqlTierHourly[tier]; ok {
			hourly = rate
			priced = true
		} else if cores, ramMib, ok := parseCustomSqlTier(tier); ok {
			hourly = float64(cores)*rc.SqlVcpuHourly + (float64(ramMib)/1024.0)*rc.SqlGibHourly
			priced = true
		}
	}
	if !priced {
		return ItemEstimate{
			Name:     res.Name,
			Kind:     res.Kind,
			Platform: platform,
			Basis:    fmt.Sprintf("unpriced database tier %q", tier),
			Priced:   false,
		}
	}

	if res.HighAvailability {
		hourly *= 2.0
	}
	diskGib := res.DiskGib
	if diskGib <= 0 {
		diskGib = 20
	}
	diskMultiplier := 1.0
	if res.HighAvailability {
		diskMultiplier = 2.0
	}
	hourly += (float64(diskGib) * rc.SqlDiskGibMonthly * diskMultiplier) / HoursPerMonth

	haSuffix := ""
	if res.HighAvailability {
		haSuffix = " HA"
	}
	return ItemEstimate{
		Name:       res.Name,
		Kind:       res.Kind,
		Platform:   platform,
		HourlyUsd:  round4(hourly),
		DailyUsd:   round2(hourly * HoursPerDay),
		MonthlyUsd: round2(hourly * HoursPerMonth),
		YearlyUsd:  round2(hourly * HoursPerYear),
		Basis:      fmt.Sprintf("%s%s + %d GiB SSD", tier, haSuffix, diskGib),
		Priced:     true,
	}
}

func estimateMemoryStore(res topology.ResourceSpec, platform string, rc RateCard) ItemEstimate {
	nodeType := strings.TrimSpace(res.NodeType)
	if nodeType == "" {
		nodeType = "default"
	}
	perNode, ok := rc.MemoryStoreNodeHourly[nodeType]
	if !ok {
		perNode, ok = rc.MemoryStoreNodeHourly["default"]
	}
	if !ok || perNode <= 0 {
		return ItemEstimate{
			Name:     res.Name,
			Kind:     res.Kind,
			Platform: platform,
			Basis:    fmt.Sprintf("unpriced memory store nodeType %q", nodeType),
			Priced:   false,
		}
	}
	shards := res.ShardCount
	if shards <= 0 {
		shards = 1
	}
	nodesPerShard := 1 + res.ReplicaCount
	totalNodes := shards * nodesPerShard
	hourly := perNode * float64(totalNodes)
	return ItemEstimate{
		Name:       res.Name,
		Kind:       res.Kind,
		Platform:   platform,
		HourlyUsd:  round4(hourly),
		DailyUsd:   round2(hourly * HoursPerDay),
		MonthlyUsd: round2(hourly * HoursPerMonth),
		YearlyUsd:  round2(hourly * HoursPerYear),
		Basis:      fmt.Sprintf("%d node(s) %s (%d shard x %d)", totalNodes, nodeType, shards, nodesPerShard),
		Priced:     true,
	}
}

// parseCustomSqlTier parses Cloud SQL custom tiers like "db-custom-2-7680".
func parseCustomSqlTier(tier string) (cores int, ramMib int, ok bool) {
	rest, found := strings.CutPrefix(tier, "db-custom-")
	if !found {
		return 0, 0, false
	}
	parts := strings.Split(rest, "-")
	if len(parts) != 2 {
		return 0, 0, false
	}
	c, err1 := strconv.Atoi(parts[0])
	r, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || c <= 0 || r <= 0 {
		return 0, 0, false
	}
	return c, r, true
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
