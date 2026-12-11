package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type CPAConfig struct {
	AuthsDir          string
	PriorityDir       string
	LamplighterDir    string
	ContainerAuthDir  string
	CPAMPBaseURL      string
	AdminKeyEnv       string
	AdminKeyFile      string
	HistoryGroupsFile string
}

type CPACollector struct {
	cfg    CPAConfig
	client *http.Client
	nowFn  func() time.Time

	keyMu         sync.Mutex
	lastKeyMtime  time.Time
	lastKeySize   int64
	lastKeyExists bool

	lampStateMu    sync.Mutex
	lastLampMtime  time.Time
	lastLampSize   int64
	lastLampExists bool

	groupsWatchMu         sync.Mutex
	lastGroupsWatchMtime  time.Time
	lastGroupsWatchSize   int64
	lastGroupsWatchExists bool

	groupsLoadMu            sync.Mutex
	groupsLoaded            bool
	lastGroupsLoadMtime     time.Time
	lastGroupsLoadSize      int64
	lastGroupsLoadExists    bool
	lastValidGroups         *parsedHistoryGroups
	lastValidResolvedGroups *parsedHistoryGroups

	histFileMu    sync.Mutex
	histFileCache map[string]cachedLampFile

	fbCacheMu sync.Mutex
	fbCache   map[forecastBaseCacheKey]cachedForecastBase

	priceCacheMu sync.Mutex
	priceCache   map[string]modelPriceEntry
	priceCacheAt time.Time

	analyticsCacheMu sync.Mutex
	analyticsCache   *cachedCPAMPAnalytics

	histStoreMu sync.RWMutex
	histStore   *cpaHistoryStore
}

func NewCPACollector(cfg CPAConfig) *CPACollector {
	return &CPACollector{
		cfg: cfg,
		client: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				Proxy:               nil, // Direct internal network connection only
				MaxIdleConns:        16,
				IdleConnTimeout:     60 * time.Second,
				TLSHandshakeTimeout: 5 * time.Second,
			},
		},
		nowFn:         time.Now,
		histFileCache: map[string]cachedLampFile{},
		fbCache:       map[forecastBaseCacheKey]cachedForecastBase{},
	}
}

func (c *CPACollector) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

// CheckLamplighterStateChanged performs a lightweight read-only os.Stat check on
// lamplighter/state.json and returns true when its ModTime or Size has changed.
func (c *CPACollector) CheckLamplighterStateChanged() bool {
	if strings.TrimSpace(c.cfg.LamplighterDir) == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(c.cfg.LamplighterDir, "state.json"))
	c.lampStateMu.Lock()
	defer c.lampStateMu.Unlock()

	if err != nil {
		c.lastLampExists = false
		c.lastLampMtime = time.Time{}
		c.lastLampSize = 0
		return false
	}
	changed := !c.lastLampExists || !info.ModTime().Equal(c.lastLampMtime) || info.Size() != c.lastLampSize
	c.lastLampExists = true
	c.lastLampMtime = info.ModTime()
	c.lastLampSize = info.Size()
	return changed
}

// CheckSecretKeyChanged checks if the secret key file was created/updated since last check.
func (c *CPACollector) CheckSecretKeyChanged() bool {
	if strings.TrimSpace(c.cfg.AdminKeyEnv) != "" {
		return false
	}
	if c.cfg.AdminKeyFile == "" {
		return false
	}
	info, err := os.Stat(c.cfg.AdminKeyFile)
	c.keyMu.Lock()
	defer c.keyMu.Unlock()

	if err != nil {
		changed := c.lastKeyExists
		c.lastKeyExists = false
		c.lastKeyMtime = time.Time{}
		c.lastKeySize = 0
		return changed
	}
	changed := !c.lastKeyExists || !info.ModTime().Equal(c.lastKeyMtime) || info.Size() != c.lastKeySize
	c.lastKeyExists = true
	c.lastKeyMtime = info.ModTime()
	c.lastKeySize = info.Size()
	return changed
}

func (c *CPACollector) readAdminKey() string {
	if envKey := strings.TrimSpace(c.cfg.AdminKeyEnv); envKey != "" {
		return envKey
	}
	if c.cfg.AdminKeyFile == "" {
		return ""
	}
	raw, err := os.ReadFile(c.cfg.AdminKeyFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// Internal account representation; NEVER serialized to public API.
type internalCPAAccount struct {
	rowKey              string
	fileName            string
	provider            string
	email               string
	label               string
	projectID           string
	authIndex           string
	disabled            bool
	tier                string
	codeName            string
	publicID            string
	groupID             string
	groupScope          string
	sortKey             string
	members             []internalCPAMember
	sharedHistory       *AntigravitySharedHistoryMeta
	windows             []internalCPAWindow
	hasHistory          bool
	hasRecentBuckets    bool
	recentBuckets       []AntigravityRecentBucket
	recentWindowSuccess int64
	recentWindowFailure int64
	recentWindowRate    *float64
	maxWindowLastSeenMs int64
	history             AntigravityAccountHistory
}

func (a *internalCPAAccount) effectiveMembers() []internalCPAMember {
	if len(a.members) > 0 {
		return a.members
	}
	prov := a.provider
	if prov == "" {
		prov = "antigravity"
	}
	return []internalCPAMember{{
		fileName:    a.fileName,
		provider:    prov,
		email:       a.email,
		label:       a.label,
		projectID:   a.projectID,
		authIndex:   a.authIndex,
		active:      !a.disabled,
		configOrder: 0,
	}}
}

func cloneSharedHistoryMeta(m *AntigravitySharedHistoryMeta) *AntigravitySharedHistoryMeta {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

const (
	cpampRecentBucketCount    = 20
	cpampRecentWindowMinutes  = 200
	lampMaxHistoryDays        = 37 // cover 36d + TZ margin
	lampResetDriftSec         = 60
	lampCrossMemberOverlapSec = 60
	lampResetJumpPercent      = 5.0
	lampDefaultStepSec        = 900 // 15 minutes
	lampGlitchMaxPoints       = 6
	lampGlitchMaxSpanSec      = 2 * 3600
	lampTailUnconfirmedPoints = 2
	lampTailConfirmSpanSec    = 600 // 10 minutes
	modelPricesCacheTTL       = 10 * time.Minute
	analyticsMinRefreshGap    = 15 * time.Second
	analyticsIdleRefreshTTL   = 5 * time.Minute
	analyticsWindowAlignMs    = 5 * 60 * 1000
)

type lampParsedSample struct {
	AuthIndex string
	Window    string
	T         int64
	R         float64
	X         int64
}

type cachedLampFile struct {
	Size    int64
	ModTime time.Time
	Samples []lampParsedSample
}

type lampHistoryPoint struct {
	T int64
	R float64
	X int64
}

type forecastBaseCacheKey struct {
	AccountKey   string
	WindowKey    string
	WinStartMs   int64
	ObservedAtMs int64
	GroupsSig    string
}

type cachedForecastBase struct {
	Item     cpampWindowUsageItem
	CachedAt time.Time
}

type cpaWindowHistory struct {
	Key                       string
	Group                     string
	Label                     string
	WindowKind                string // "5h" | "7d"
	DurationSeconds           int64
	Remaining                 float64
	ResetSec                  int64 // effective reset sec (0 if unopened full or expired)
	RawResetSec               int64
	ObservedSec               int64
	Stale                     bool
	HasPostSampleCheck        bool
	PostSampleCostUSD         float64
	PostSampleTokens          int64
	PostSampleRequests        int64
	EstimatedRemainingPercent *float64
	Points                    []lampHistoryPoint
}

type cpaAccountHistoryStore struct {
	PublicID string
	Tier     string
	Windows  map[string]*cpaWindowHistory
}

type cpaHistoryStore struct {
	UpdatedAtSec int64
	Accounts     map[string]*cpaAccountHistoryStore
}

type internalCPAWindow struct {
	key                       string
	label                     string
	group                     string
	providerWindowID          string
	durationSeconds           int64
	modelScopeKey             string // "claude_gpt" | "gemini" | ""
	remainingPercent          float64
	resetAtMs                 int64
	observedAtMs              int64
	stale                     bool
	fromPriority              bool
	priorityResetOrExhausted  bool
	hasCurrentUsage           bool
	currentRequests           int64
	currentTokens             int64
	currentCost               float64
	hasForecast               bool
	forecastBasis             string
	forecastTokens            int64
	forecastCost              float64
	hasPostSampleCheck        bool
	postSampleCostUSD         float64
	postSampleTokens          int64
	postSampleRequests        int64
	estimatedRemainingPercent *float64
}

// Local file schemas
type rawAuthFile struct {
	Type      string `json:"type"`
	Provider  string `json:"provider"`
	Disabled  bool   `json:"disabled"`
	Email     string `json:"email"`
	ProjectID string `json:"project_id"`
}

type rawLamplighterState struct {
	Groups map[string]rawLampGroup `json:"groups"`
	Plans  map[string]rawLampPlan  `json:"plans"`
}

type rawLampGroup struct {
	ActiveWindows []string                 `json:"active_windows"`
	Label         string                   `json:"label"`
	LastSeen      int64                    `json:"last_seen"`
	Windows       map[string]rawLampWindow `json:"windows"`
}

type rawLampWindow struct {
	Severity  string  `json:"severity"`
	Remaining float64 `json:"remaining"`
	Reset     string  `json:"reset"`
	LastSeen  int64   `json:"last_seen"`
	Long      bool    `json:"long"`
}

type rawLampPlan struct {
	Plan    string `json:"plan"`
	Checked int64  `json:"checked"`
}

type rawLampHistoryLine struct {
	Kind      string  `json:"k"`
	Timestamp int64   `json:"t"`
	Group     string  `json:"g"`
	Window    string  `json:"w"`
	Remaining float64 `json:"r"`
	Reset     int64   `json:"x"`
	Status    string  `json:"s"`
}

type rawPriorityState struct {
	Entries   map[string]rawPriorityEntry `json:"entries"`
	PlanTiers map[string]rawPriorityTier  `json:"plan_tiers"`
}

type rawPriorityEntry struct {
	Provider             string  `json:"provider"`
	ModelGroup           string  `json:"model_group"`
	AuthIndex            string  `json:"auth_index"`
	ObservedAt           string  `json:"observed_at"`
	ShortWindowResetAt   string  `json:"short_window_reset_at"`
	ShortWindowRemaining float64 `json:"short_window_remaining"`
	LongWindowResetAt    string  `json:"long_window_reset_at"`
	LongWindowRemaining  float64 `json:"long_window_remaining"`
	ArgonWindowResetAt   string  `json:"argon_window_reset_at"`
	ArgonWindowRemaining float64 `json:"argon_window_remaining"`
	PlanType             string  `json:"plan_type"`
}

type rawPriorityTier struct {
	PlanType   string `json:"plan_type"`
	ObservedAt string `json:"observed_at"`
}

// CPAMP API schemas
type cpampAuthFilesResp struct {
	Files []cpampAuthFile `json:"files"`
}

type cpampRecentBucket struct {
	Time    string `json:"time"`
	Success int64  `json:"success"`
	Failed  int64  `json:"failed"`
}

type cpampAuthFile struct {
	Name           string              `json:"name"`
	ID             string              `json:"id"`
	Provider       string              `json:"provider"`
	Type           string              `json:"type"`
	Email          string              `json:"email"`
	Account        string              `json:"account"`
	Label          string              `json:"label"`
	ProjectID      string              `json:"project_id"`
	AuthIndex      json.RawMessage     `json:"auth_index"`
	Disabled       bool                `json:"disabled"`
	Status         string              `json:"status"`
	RecentRequests []cpampRecentBucket `json:"recent_requests"`
}

type cpampHistoryReq struct {
	Accounts []cpampAccountTarget `json:"accounts"`
	CatchUp  bool                 `json:"catch_up"`
}

type cpampAccountTarget struct {
	RowKey                string `json:"row_key"`
	AccountSnapshot       string `json:"account_snapshot,omitempty"`
	AuthLabelSnapshot     string `json:"auth_label_snapshot,omitempty"`
	AuthFileSnapshot      string `json:"auth_file_snapshot,omitempty"`
	AuthProviderSnapshot  string `json:"auth_provider_snapshot,omitempty"`
	AuthProjectIDSnapshot string `json:"auth_project_id_snapshot,omitempty"`
	AuthIndex             string `json:"auth_index,omitempty"`
	Source                string `json:"source,omitempty"`
}

type cpampHistoryResp struct {
	Items         []cpampHistoryItem `json:"items"`
	GeneratedAtMs int64              `json:"generated_at_ms"`
}

type cpampHistoryItem struct {
	RowKey         string               `json:"row_key"`
	Matched        bool                 `json:"matched"`
	TotalRequests  int64                `json:"total_requests"`
	SuccessCalls   int64                `json:"success_calls"`
	FailureCalls   int64                `json:"failure_calls"`
	TotalTokens    int64                `json:"total_tokens"`
	TotalCost      float64              `json:"total_cost"`
	SuccessRate    *float64             `json:"success_rate"`
	SyncStatus     string               `json:"sync_status"`
	LatestRequest  *cpampRecentRequest  `json:"latest_request"`
	RecentRequests []cpampRecentRequest `json:"recent_requests"`
}

type cpampRecentRequest struct {
	Failed      *bool  `json:"failed"`
	Success     *bool  `json:"success"`
	OK          *bool  `json:"ok"`
	StatusCode  int    `json:"status_code"`
	Status      string `json:"status"`
	TimestampMs int64  `json:"timestamp_ms"`
	Timestamp   int64  `json:"timestamp"`
}

type cpampWindowUsageReq struct {
	Windows []cpampWindowTarget `json:"windows"`
}

type cpampModelScope struct {
	Kind     string `json:"kind"`
	Key      string `json:"key,omitempty"`
	Complete bool   `json:"complete"`
}

type cpampWindowTarget struct {
	RequestKey            string           `json:"request_key"`
	RowKey                string           `json:"row_key"`
	WindowKey             string           `json:"window_key"`
	ProviderWindowID      string           `json:"provider_window_id"`
	Period                string           `json:"period"` // current | previous | previous_equal_range
	FromMs                int64            `json:"from_ms"`
	ToMs                  int64            `json:"to_ms"`
	ModelScope            *cpampModelScope `json:"model_scope,omitempty"`
	AccountSnapshot       string           `json:"account_snapshot,omitempty"`
	AuthLabelSnapshot     string           `json:"auth_label_snapshot,omitempty"`
	AuthFileSnapshot      string           `json:"auth_file_snapshot,omitempty"`
	AuthProviderSnapshot  string           `json:"auth_provider_snapshot,omitempty"`
	AuthProjectIDSnapshot string           `json:"auth_project_id_snapshot,omitempty"`
	AuthIndex             string           `json:"auth_index,omitempty"`
	Source                string           `json:"source,omitempty"`
}

type cpampWindowUsageResp struct {
	Items []cpampWindowUsageItem `json:"items"`
}

type cpampWindowUsageItem struct {
	RequestKey       string  `json:"request_key"`
	RowKey           string  `json:"row_key"`
	WindowKey        string  `json:"window_key"`
	ProviderWindowID string  `json:"provider_window_id"`
	Period           string  `json:"period"`
	FromMs           int64   `json:"from_ms"`
	ToMs             int64   `json:"to_ms"`
	Matched          bool    `json:"matched"`
	TotalRequests    int64   `json:"total_requests"`
	TotalTokens      int64   `json:"total_tokens"`
	TotalCost        float64 `json:"total_cost"`
	LastSeenMs       int64   `json:"last_seen_ms"`
	ScopeMatchStatus string  `json:"scope_match_status"`
}

type cpampAnalyticsReq struct {
	FromMs  int64                 `json:"from_ms"`
	ToMs    int64                 `json:"to_ms"`
	Include cpampAnalyticsInclude `json:"include"`
	Filters cpampAnalyticsFilters `json:"filters"`
}

type cpampAnalyticsInclude struct {
	AccountStats bool `json:"account_stats"`
}

type cpampAnalyticsFilters struct {
	Providers   []string `json:"providers,omitempty"`
	AuthIndices []string `json:"auth_indices,omitempty"`
}

type cpampAnalyticsResp struct {
	GeneratedAtMs int64                  `json:"generated_at_ms"`
	Granularity   string                 `json:"granularity"`
	AccountStats  []cpampAccountStatItem `json:"account_stats"`
}

type cpampAccountStatItem struct {
	ID                   string                  `json:"id"`
	AccountSnapshot      string                  `json:"account_snapshot"`
	AuthLabelSnapshot    string                  `json:"auth_label_snapshot"`
	AuthProviderSnapshot string                  `json:"auth_provider_snapshot"`
	AuthIndices          []json.RawMessage       `json:"auth_indices"`
	Sources              []string                `json:"sources"`
	Calls                int64                   `json:"calls"`
	Requests             int64                   `json:"requests"`
	SuccessCalls         int64                   `json:"success_calls"`
	FailureCalls         int64                   `json:"failure_calls"`
	TotalTokens          int64                   `json:"total_tokens"`
	Cost                 float64                 `json:"cost"`
	InputTokens          int64                   `json:"input_tokens"`
	CachedTokens         int64                   `json:"cached_tokens"`
	CacheReadTokens      int64                   `json:"cache_read_tokens"`
	CacheCreationTokens  int64                   `json:"cache_creation_tokens"`
	LastSeenMs           int64                   `json:"last_seen_ms"`
	Models               []cpampAccountModelStat `json:"models"`
}

type cpampAccountModelStat struct {
	Model               string  `json:"model"`
	Calls               int64   `json:"calls"`
	Requests            int64   `json:"requests"`
	SuccessCalls        int64   `json:"success_calls"`
	FailureCalls        int64   `json:"failure_calls"`
	InputTokens         int64   `json:"input_tokens"`
	CachedTokens        int64   `json:"cached_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CacheHitTokens      int64   `json:"cache_hit_tokens"`
	CacheHitInputTokens int64   `json:"cache_hit_input_tokens"`
	TotalTokens         int64   `json:"total_tokens"`
	Cost                float64 `json:"cost"`
}

type cpampModelPricesResp struct {
	Prices map[string]cpampModelPrice `json:"prices"`
}

type cpampModelPrice struct {
	Prompt              float64  `json:"prompt"`
	CacheRead           *float64 `json:"cacheRead"`
	CacheReadSnake      *float64 `json:"cache_read"`
	Cache               *float64 `json:"cache"`
	PromptConfigured    *bool    `json:"promptConfigured,omitempty"`
	CacheReadConfigured *bool    `json:"cacheReadConfigured,omitempty"`
	CacheConfigured     *bool    `json:"cacheConfigured,omitempty"`
}

type modelPriceEntry struct {
	prompt    float64
	cacheRead float64
}

type cachedAccountCacheStats struct {
	InputTokens       int64
	CachedTokens      int64
	CacheHitRate      *float64
	CacheSavedCost    float64
	InputTokens24h    int64
	CachedTokens24h   int64
	CacheHitRate24h   *float64
	CacheSavedCost24h float64
	ModelUsage        []AntigravityModelUsage
	ModelUsage24h     []AntigravityModelUsage
	ModelUsage5h      []AntigravityModelUsage
	ModelUsage7d      []AntigravityModelUsage
}

type cachedCPAMPAnalytics struct {
	accountsSig      string
	windowCyclesSig  string
	maxLatestReqMs   int64
	totalRequests    int64
	fetchedAt        time.Time
	byAccountKey     map[string]cachedAccountCacheStats
	poolModelUsage   []AntigravityModelUsage
	poolModelUsage24 []AntigravityModelUsage
	poolModelUsage5h []AntigravityModelUsage
	poolModelUsage7d []AntigravityModelUsage
}

type poolModelUsageResult struct {
	All   []AntigravityModelUsage
	H24   []AntigravityModelUsage
	Win5h []AntigravityModelUsage
	Win7d []AntigravityModelUsage
}

func (c *CPACollector) Collect(ctx context.Context) AntigravityPool {
	now := c.now()
	nowMs := now.UnixMilli()

	pool := AntigravityPool{
		UpdatedAtMs: nowMs,
		Summary: AntigravityPoolSummary{
			TierCounts: map[string]int{},
		},
		Accounts: []AntigravityAccount{},
	}

	// 1. Read all local antigravity auth files (including disabled: true for shared history groups)
	allAuths, err := c.loadAllAuths()
	if err != nil {
		pool.Online = false
		pool.Status = "offline"
		pool.StatusMessage = "无法读取 Antigravity 凭证目录"
		pool.CPAMPStatus = "error"
		return pool
	}

	// 2. Read local lamplighter & priority state files
	lampState := c.loadLamplighterState()
	prioState := c.loadPriorityState()

	// 3. Optional CPAMP enrichment (graceful degradation if key missing or error)
	adminKey := c.readAdminKey()
	cpampAuthByFile := map[string]cpampAuthFile{}
	if adminKey == "" {
		pool.CPAMPStatus = "no_key"
		pool.CPAMPMessage = "待接入密钥"
	} else {
		authFiles, statusCode, fetchErr := c.fetchCPAMPAuthFiles(ctx, adminKey)
		if fetchErr != nil {
			if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
				pool.CPAMPStatus = "unauthorized"
				pool.CPAMPMessage = "密钥校验失败"
			} else {
				pool.CPAMPStatus = "error"
				pool.CPAMPMessage = "CPAMP 服务暂不可达"
				log.Printf("[cpa] auth-files fetch failed (status=%d)", statusCode)
			}
		} else {
			pool.CPAMPStatus = "ok"
			for _, f := range authFiles {
				if name := strings.TrimSpace(f.Name); name != "" {
					cpampAuthByFile[name] = f
				}
			}
		}
	}

	// Reconcile auth_index / disabled / label from CPAMP auth-files across all local auths
	for _, a := range allAuths {
		if cf, ok := cpampAuthByFile[a.fileName]; ok {
			if cf.Disabled {
				a.disabled = true
			}
			if idx := parseRawStringOrInt(cf.AuthIndex); idx != "" {
				a.authIndex = idx
			}
			if cf.Label != "" {
				a.label = cf.Label
			}
			if a.email == "" {
				if cf.Email != "" {
					a.email = cf.Email
				} else if cf.Account != "" {
					a.email = cf.Account
				}
			}
			if a.projectID == "" && cf.ProjectID != "" {
				a.projectID = cf.ProjectID
			}
		}
		if a.label == "" {
			a.label = a.email
		}
	}

	// 3b. Hot-load optional shared history groups and resolve logical accounts
	groupsCfg := c.loadHistoryGroups()
	filtered, groupsSig := c.resolveWithFallback(groupsCfg, allAuths, cpampAuthByFile, lampState, prioState, now.Unix())

	// 4. Populate quota windows from lamplighter (+ strict priority fallback)
	for _, acc := range filtered {
		acc.windows = buildLogicalAccountWindows(acc, lampState, prioState, nowMs)
	}

	// 4b. Pre-load cached 36-day lamplighter history and reconcile live windows against
	// unconfirmed premature false-reset tail glitches before CPAMP forecast / post-sample delta.
	collectedHistory := c.collectHistoryPointsByAccount(filtered, now.Unix())
	reconcileLiveWindowsWithHistory(filtered, collectedHistory, now.Unix(), nowMs)

	// 5. Query CPAMP account-history & account-window-usage BEFORE refreshing history store
	// so post-sample delta / estimated_remaining_percent can be surfaced on history series.
	var poolModels poolModelUsageResult
	if adminKey != "" && pool.CPAMPStatus == "ok" && len(filtered) > 0 {
		if statusCode, hErr := c.enrichHistory(ctx, adminKey, filtered); hErr != nil {
			if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
				pool.CPAMPStatus = "unauthorized"
				pool.CPAMPMessage = "密钥校验失败"
			} else {
				pool.CPAMPStatus = "error"
				pool.CPAMPMessage = "历史统计拉取异常"
				log.Printf("[cpa] account-history failed (status=%d)", statusCode)
			}
		}
		if pool.CPAMPStatus == "ok" {
			if statusCode, wErr := c.enrichWindowUsageWithSig(ctx, adminKey, filtered, nowMs, groupsSig); wErr != nil {
				log.Printf("[cpa] account-window-usage warning (status=%d)", statusCode)
			}
			poolModels = c.enrichCacheAnalyticsWithSig(ctx, adminKey, filtered, now, groupsSig)
		}
	}

	// 6. Refresh 36-day lamplighter history store in memory (reusing pre-loaded cached samples)
	c.refreshHistoryStoreWithCollected(filtered, collectedHistory, now)

	// 7. Build strictly sanitized public DTOs and summary
	winSum := map[string]float64{}
	winCnt := map[string]int{}
	winLabel := map[string]string{
		"claude_5h":     "Claude 5h",
		"claude_weekly": "Claude 周额度",
		"gemini_5h":     "Gemini 5h",
		"gemini_weekly": "Gemini 周额度",
		"argon_weekly":  "Argon 周额度",
	}

	var totalReq, totalSuccessCalls, totalTok int64
	var totalCost float64
	var sumInputTok, sumCachedTok int64
	var sumInputTok24h, sumCachedTok24h int64
	var totalCacheSavedCost float64
	hasAnyHistory := false

	for _, acc := range filtered {
		pool.Summary.TierCounts[acc.tier]++

		if acc.hasRecentBuckets {
			acc.history.HasRecentBuckets = true
			acc.history.RecentWindowMinutes = cpampRecentWindowMinutes
			acc.history.RecentWindowSuccess = acc.recentWindowSuccess
			acc.history.RecentWindowFailure = acc.recentWindowFailure
			acc.history.RecentWindowRate = acc.recentWindowRate
			acc.history.RecentBuckets = acc.recentBuckets
			acc.history.RecentBars = nil
		} else {
			if acc.history.RecentBuckets == nil {
				acc.history.RecentBuckets = []AntigravityRecentBucket{}
			}
			if acc.history.RecentBars == nil {
				acc.history.RecentBars = []AntigravityRecentBar{}
			}
		}

		if acc.history.Available {
			hasAnyHistory = true
			totalReq += acc.history.TotalRequests
			totalSuccessCalls += acc.history.SuccessCalls
			totalTok += acc.history.TotalTokens
			totalCost += acc.history.TotalCost
			if acc.history.InputTokens > 0 {
				sumInputTok += acc.history.InputTokens
				sumCachedTok += acc.history.CachedTokens
			}
			if acc.history.InputTokens24h > 0 {
				sumInputTok24h += acc.history.InputTokens24h
				sumCachedTok24h += acc.history.CachedTokens24h
			}
			if acc.history.CacheSavedCost > 0 {
				totalCacheSavedCost += acc.history.CacheSavedCost
			}
		} else if pool.CPAMPStatus != "ok" {
			acc.history.StatusNote = pool.CPAMPMessage
		}

		pubWindows := make([]AntigravityWindow, 0, len(acc.windows))
		allExhausted := len(acc.windows) > 0
		anyExhausted := false
		anyLow := false

		for _, w := range acc.windows {
			usedPct := clampPercent(100.0 - w.remainingPercent)
			pubWindows = append(pubWindows, AntigravityWindow{
				Key:                       w.key,
				Label:                     w.label,
				Group:                     w.group,
				DurationSeconds:           w.durationSeconds,
				RemainingPercent:          round3(w.remainingPercent),
				UsedPercent:               round3(usedPct),
				ResetAtMs:                 w.resetAtMs,
				ObservedAtMs:              w.observedAtMs,
				Stale:                     w.stale,
				HasCurrentUsage:           w.hasCurrentUsage,
				CurrentRequests:           w.currentRequests,
				CurrentTokens:             w.currentTokens,
				CurrentCost:               round2(w.currentCost),
				HasForecast:               w.hasForecast,
				ForecastBasis:             w.forecastBasis,
				ForecastTokens:            w.forecastTokens,
				ForecastCost:              round2(w.forecastCost),
				PostSampleCostUSD:         round4(w.postSampleCostUSD),
				PostSampleTokens:          w.postSampleTokens,
				PostSampleRequests:        w.postSampleRequests,
				EstimatedRemainingPercent: w.estimatedRemainingPercent,
			})
			winSum[w.key] += w.remainingPercent
			winCnt[w.key]++

			if w.remainingPercent > 0.01 {
				allExhausted = false
			} else {
				anyExhausted = true
			}
			if w.remainingPercent < 20 {
				anyLow = true
			}
		}

		accStatus, accLabel := "available", "可用"
		if len(acc.windows) == 0 {
			accStatus, accLabel = "unknown", "待采样"
		} else if allExhausted {
			accStatus, accLabel = "exhausted", "已耗尽"
		} else if anyExhausted {
			accStatus, accLabel = "limited", "部分受限"
		} else if anyLow {
			accStatus, accLabel = "limited", "余量偏低"
		}

		pool.Accounts = append(pool.Accounts, AntigravityAccount{
			ID:            acc.publicID,
			CodeName:      acc.codeName,
			Tier:          acc.tier,
			Status:        accStatus,
			StatusLabel:   accLabel,
			SharedHistory: cloneSharedHistoryMeta(acc.sharedHistory),
			History:       acc.history,
			Windows:       pubWindows,
			HasHistory:    acc.hasHistory,
		})
	}

	pool.Summary.ActiveAccounts = len(filtered)
	pool.Summary.TotalRequests = totalReq
	pool.Summary.TotalTokens = totalTok
	pool.Summary.TotalCost = round2(totalCost)
	if hasAnyHistory && totalReq > 0 {
		pool.Summary.WeightedSuccessRate = floatPtr(round2(float64(totalSuccessCalls) / float64(totalReq) * 100.0))
	}
	if sumInputTok > 0 {
		clamped := sumCachedTok
		if clamped > sumInputTok {
			clamped = sumInputTok
		}
		if clamped < 0 {
			clamped = 0
		}
		pool.Summary.WeightedCacheHitRate = floatPtr(round2(clampPercent(float64(clamped) / float64(sumInputTok) * 100.0)))
	}
	if sumInputTok24h > 0 {
		clamped := sumCachedTok24h
		if clamped > sumInputTok24h {
			clamped = sumInputTok24h
		}
		if clamped < 0 {
			clamped = 0
		}
		pool.Summary.WeightedCacheHitRate24h = floatPtr(round2(clampPercent(float64(clamped) / float64(sumInputTok24h) * 100.0)))
	}
	pool.Summary.TotalCacheSavedCost = round2(totalCacheSavedCost)
	pool.Summary.ModelUsage = poolModels.All
	pool.Summary.ModelUsage24h = poolModels.H24
	pool.Summary.ModelUsage5h = poolModels.Win5h
	pool.Summary.ModelUsage7d = poolModels.Win7d

	windowOrder := []string{"claude_5h", "claude_weekly", "gemini_5h", "gemini_weekly", "argon_weekly"}
	for _, wk := range windowOrder {
		if cnt := winCnt[wk]; cnt > 0 {
			pool.Summary.WindowAverages = append(pool.Summary.WindowAverages, AntigravityWindowAverage{
				Key:                 wk,
				Label:               winLabel[wk],
				AvgRemainingPercent: round2(winSum[wk] / float64(cnt)),
				AccountCount:        cnt,
			})
		}
	}

	pool.Online = true
	if pool.CPAMPStatus == "ok" {
		pool.Status = "online"
	} else {
		pool.Status = "degraded"
		pool.StatusMessage = pool.CPAMPMessage
	}
	return pool
}

func (c *CPACollector) loadAllAuths() ([]*rawLoadedAuth, error) {
	entries, err := os.ReadDir(c.cfg.AuthsDir)
	if err != nil {
		return nil, err
	}
	var result []*rawLoadedAuth
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".json") {
			continue
		}
		rawBytes, rErr := os.ReadFile(filepath.Join(c.cfg.AuthsDir, ent.Name()))
		if rErr != nil {
			continue
		}
		var af rawAuthFile
		if jErr := json.Unmarshal(rawBytes, &af); jErr != nil {
			continue
		}
		prov := strings.ToLower(strings.TrimSpace(af.Type))
		if prov == "" {
			prov = strings.ToLower(strings.TrimSpace(af.Provider))
		}
		if prov == "" {
			prov = "antigravity"
		}
		if prov != "antigravity" {
			continue
		}
		authIdx := computeCPAAuthIndex(prov, c.cfg.ContainerAuthDir, ent.Name())
		result = append(result, &rawLoadedAuth{
			fileName:  ent.Name(),
			provider:  prov,
			email:     strings.TrimSpace(af.Email),
			projectID: strings.TrimSpace(af.ProjectID),
			authIndex: authIdx,
			disabled:  af.Disabled,
		})
	}
	return result, nil
}

func computeCPAAuthIndex(provider, containerAuthDir, fileName string) string {
	dir := strings.TrimRight(strings.TrimSpace(containerAuthDir), "/")
	if dir == "" {
		dir = "/root/.cli-proxy-api"
	}
	key := fmt.Sprintf("%s:%s/%s", provider, dir, fileName)
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:16]
}

func (c *CPACollector) loadLamplighterState() *rawLamplighterState {
	raw, err := os.ReadFile(filepath.Join(c.cfg.LamplighterDir, "state.json"))
	if err != nil {
		return nil
	}
	var st rawLamplighterState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil
	}
	return &st
}

func (c *CPACollector) loadPriorityState() *rawPriorityState {
	raw, err := os.ReadFile(filepath.Join(c.cfg.PriorityDir, "state.json"))
	if err != nil {
		return nil
	}
	var st rawPriorityState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil
	}
	return &st
}

func resolveCPATier(authIndex string, prio *rawPriorityState, lamp *rawLamplighterState) string {
	if prio != nil {
		if pt, ok := prio.PlanTiers[authIndex]; ok && pt.PlanType != "" {
			if t := normalizeAntigravityTier(pt.PlanType); t != "Unknown" {
				return t
			}
		}
		for _, suffix := range []string{"|model_group=gemini", "|model_group=claude_gpt"} {
			if ent, ok := prio.Entries[authIndex+suffix]; ok && ent.PlanType != "" {
				if t := normalizeAntigravityTier(ent.PlanType); t != "Unknown" {
					return t
				}
			}
		}
	}
	if lamp != nil {
		if lp, ok := lamp.Plans[authIndex]; ok && lp.Plan != "" {
			if t := normalizeAntigravityTier(lp.Plan); t != "Unknown" {
				return t
			}
		}
	}
	return "Unknown"
}

func parseRFC3339Ms(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UnixMilli()
	}
	return 0
}

func buildAccountWindows(authIndex, tier string, lamp *rawLamplighterState, prio *rawPriorityState, nowMs int64) []internalCPAWindow {
	type winDef struct {
		key             string
		label           string
		group           string
		lampGroupSuffix string
		lampWinKey      string
		prioGroup       string
		prioField       string // short | long | argon
		durationSeconds int64
		modelScopeKey   string
		proOnly         bool
	}

	defs := []winDef{
		{
			key: "claude_5h", label: "Claude 5h", group: "claude",
			lampGroupSuffix: "claude-and-gpt-models", lampWinKey: "3p-5h",
			prioGroup: "claude_gpt", prioField: "short",
			durationSeconds: 5 * 3600, modelScopeKey: "claude_gpt",
		},
		{
			key: "claude_weekly", label: "Claude 周额度", group: "claude",
			lampGroupSuffix: "claude-and-gpt-models", lampWinKey: "3p-weekly",
			prioGroup: "claude_gpt", prioField: "long",
			durationSeconds: 7 * 86400, modelScopeKey: "claude_gpt",
		},
		{
			key: "gemini_5h", label: "Gemini 5h", group: "gemini",
			lampGroupSuffix: "gemini-models", lampWinKey: "gemini-5h",
			prioGroup: "gemini", prioField: "short",
			durationSeconds: 5 * 3600, modelScopeKey: "gemini",
		},
		{
			key: "gemini_weekly", label: "Gemini 周额度", group: "gemini",
			lampGroupSuffix: "gemini-models", lampWinKey: "gemini-weekly",
			prioGroup: "gemini", prioField: "long",
			durationSeconds: 7 * 86400, modelScopeKey: "gemini",
		},
		{
			key: "argon_weekly", label: "Argon 周额度", group: "argon",
			lampGroupSuffix: "gemini-4-argon", lampWinKey: "gemini-argon-wtu-weekly",
			prioGroup: "argon", prioField: "argon",
			durationSeconds: 7 * 86400, modelScopeKey: "",
			proOnly: true,
		},
	}

	isUltra := strings.EqualFold(tier, "Ultra")
	isPro := strings.EqualFold(tier, "Pro")

	var out []internalCPAWindow
	for _, d := range defs {
		// Ultra strictly has NO independent Argon window; only Pro accounts may show Argon if present.
		if d.proOnly {
			if isUltra || !isPro {
				continue
			}
		}

		var found bool
		var rem float64
		var resetMs, obsMs int64
		var fromPriority bool
		var priorityResetOrExhausted bool

		// Primary source: lamplighter/state.json (high precision 6-decimal float remaining)
		if lamp != nil {
			groupKey := fmt.Sprintf("antigravity:%s:antigravity:%s", authIndex, d.lampGroupSuffix)
			if grp, ok := lamp.Groups[groupKey]; ok {
				if lw, ok2 := grp.Windows[d.lampWinKey]; ok2 {
					found = true
					rem = clampPercent(lw.Remaining)
					resetMs = parseRFC3339Ms(lw.Reset)
					if lw.LastSeen > 0 {
						obsMs = lw.LastSeen * 1000
					} else if grp.LastSeen > 0 {
						obsMs = grp.LastSeen * 1000
					}
				}
			}
		}

		// Secondary complementary source: antigravity-priority/state.json (rounded integer percentages).
		// STRICTLY NEVER overwrite high-precision lamplighter float percentages merely because priority
		// has a newer observed_at. Only adopt priority data under 3 strict conditions:
		//  1. lamplighter has no data for this window (!found)
		//  2. priority first caught a real new cycle reset (pReset > resetMs + 60s && pRem >= 99) on an active/anchored cycle
		//  3. priority first caught quota exhaustion circuit-breaker (rem > 0 && pRem <= 0 && pObs > obsMs)
		if prio != nil {
			pKey := fmt.Sprintf("%s|model_group=%s", authIndex, d.prioGroup)
			if pe, ok := prio.Entries[pKey]; ok {
				pObs := parseRFC3339Ms(pe.ObservedAt)
				var pRem float64
				var pReset int64
				var pValid bool
				switch d.prioField {
				case "short":
					pReset = parseRFC3339Ms(pe.ShortWindowResetAt)
					pRem = clampPercent(pe.ShortWindowRemaining)
					pValid = pReset > 0 || pRem > 0
				case "long":
					pReset = parseRFC3339Ms(pe.LongWindowResetAt)
					pRem = clampPercent(pe.LongWindowRemaining)
					pValid = pReset > 0 || pRem > 0
				case "argon":
					pReset = parseRFC3339Ms(pe.ArgonWindowResetAt)
					pRem = clampPercent(pe.ArgonWindowRemaining)
					pValid = pReset > 0
				}
				if pValid {
					durMs := d.durationSeconds * 1000
					lampUnopened := found && rem >= 99.999 && resetMs > 0 && obsMs > 0 && durMs > 0 && (resetMs-obsMs) >= (durMs-120_000)
					isRealNewCycle := found && !lampUnopened && resetMs > 0 && pReset > resetMs+60_000 && pRem >= 99
					isExhaustedNow := found && rem > 0 && pRem <= 0 && pObs > obsMs

					if !found {
						found = true
						rem = pRem
						resetMs = pReset
						obsMs = pObs
						fromPriority = true
					} else if isRealNewCycle {
						rem = pRem
						resetMs = pReset
						obsMs = pObs
						fromPriority = true
						priorityResetOrExhausted = true
					} else if isExhaustedNow {
						rem = 0
						if pReset > 0 {
							resetMs = pReset
						}
						obsMs = pObs
						fromPriority = true
						priorityResetOrExhausted = true
					} else if resetMs == 0 && pReset > 0 {
						resetMs = pReset
					}
				}
			}
		}

		if !found {
			if d.proOnly {
				continue
			}
			continue
		}

		stale := resetMs > 0 && resetMs <= nowMs
		out = append(out, internalCPAWindow{
			key:                      d.key,
			label:                    d.label,
			group:                    d.group,
			providerWindowID:         d.lampWinKey,
			durationSeconds:          d.durationSeconds,
			modelScopeKey:            d.modelScopeKey,
			remainingPercent:         rem,
			resetAtMs:                resetMs,
			observedAtMs:             obsMs,
			stale:                    stale,
			fromPriority:             fromPriority,
			priorityResetOrExhausted: priorityResetOrExhausted,
		})
	}
	return out
}

func isBetterLiveWindow(cand internalCPAWindow, candOrder int, best internalCPAWindow, bestOrder int) bool {
	if cand.stale != best.stale {
		return !cand.stale
	}
	if cand.fromPriority != best.fromPriority {
		return !cand.fromPriority
	}
	if cand.observedAtMs != best.observedAtMs {
		return cand.observedAtMs > best.observedAtMs
	}
	return candOrder > bestOrder
}

func buildLogicalAccountWindows(acc *internalCPAAccount, lamp *rawLamplighterState, prio *rawPriorityState, nowMs int64) []internalCPAWindow {
	members := acc.effectiveMembers()
	var active []internalCPAMember
	for _, m := range members {
		if m.active {
			active = append(active, m)
		}
	}
	if len(active) == 0 {
		return buildAccountWindows(acc.authIndex, acc.tier, lamp, prio, nowMs)
	}
	if len(active) == 1 {
		return buildAccountWindows(active[0].authIndex, acc.tier, lamp, prio, nowMs)
	}

	type winCandidate struct {
		win   internalCPAWindow
		order int
	}
	bestByKey := make(map[string]winCandidate, 5)
	for _, m := range active {
		wins := buildAccountWindows(m.authIndex, acc.tier, lamp, prio, nowMs)
		for _, w := range wins {
			prev, exists := bestByKey[w.key]
			if !exists || isBetterLiveWindow(w, m.configOrder, prev.win, prev.order) {
				bestByKey[w.key] = winCandidate{win: w, order: m.configOrder}
			}
		}
	}

	windowOrder := []string{"claude_5h", "claude_weekly", "gemini_5h", "gemini_weekly", "argon_weekly"}
	out := make([]internalCPAWindow, 0, len(bestByKey))
	for _, wk := range windowOrder {
		if c, ok := bestByKey[wk]; ok {
			out = append(out, c.win)
		}
	}
	return out
}

func sanitizeBucketTimeLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if (r >= '0' && r <= '9') || r == ':' || r == '-' || r == ' ' || r == '/' || r == '–' {
			b.WriteRune(r)
		}
		if b.Len() >= 24 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func normalizeCPAMPRecentBuckets(raw []cpampRecentBucket) ([]AntigravityRecentBucket, int64, int64, *float64) {
	src := raw
	if len(src) > cpampRecentBucketCount {
		src = src[len(src)-cpampRecentBucketCount:]
	}
	emptyPad := cpampRecentBucketCount - len(src)
	out := make([]AntigravityRecentBucket, 0, cpampRecentBucketCount)
	for i := 0; i < emptyPad; i++ {
		out = append(out, AntigravityRecentBucket{})
	}
	var totOk, totFail int64
	for _, item := range src {
		okCnt := item.Success
		if okCnt < 0 {
			okCnt = 0
		}
		failCnt := item.Failed
		if failCnt < 0 {
			failCnt = 0
		}
		totOk += okCnt
		totFail += failCnt
		out = append(out, AntigravityRecentBucket{
			Time:    sanitizeBucketTimeLabel(item.Time),
			Success: okCnt,
			Failed:  failCnt,
		})
	}
	var rate *float64
	if total := totOk + totFail; total > 0 {
		rate = floatPtr(round2(clampPercent(float64(totOk) / float64(total) * 100.0)))
	}
	return out, totOk, totFail, rate
}

func effectiveResetSec(tSec int64, rem float64, rawResetSec int64, durationSec int64) int64 {
	if rawResetSec <= 0 || durationSec <= 0 {
		return 0
	}
	// Unopened full quota window: upstream slides reset = t + windowDuration on every poll.
	if rem >= 99.999 && (rawResetSec-tSec) >= durationSec-120 {
		return 0
	}
	return rawResetSec
}

func (c *CPACollector) loadLamplighterHistoryFiles(histDir string) ([]lampParsedSample, error) {
	entries, err := os.ReadDir(histDir)
	if err != nil {
		return nil, err
	}
	var jsonlFiles []string
	for _, ent := range entries {
		if !ent.IsDir() && strings.HasSuffix(ent.Name(), ".jsonl") {
			jsonlFiles = append(jsonlFiles, ent.Name())
		}
	}
	sort.Strings(jsonlFiles)
	if len(jsonlFiles) > lampMaxHistoryDays {
		jsonlFiles = jsonlFiles[len(jsonlFiles)-lampMaxHistoryDays:]
	}

	keepSet := make(map[string]struct{}, len(jsonlFiles))
	for _, name := range jsonlFiles {
		keepSet[name] = struct{}{}
	}

	c.histFileMu.Lock()
	defer c.histFileMu.Unlock()

	if c.histFileCache == nil {
		c.histFileCache = map[string]cachedLampFile{}
	}
	for k := range c.histFileCache {
		if _, ok := keepSet[k]; !ok {
			delete(c.histFileCache, k)
		}
	}

	var all []lampParsedSample
	for _, name := range jsonlFiles {
		fullPath := filepath.Join(histDir, name)
		info, sErr := os.Stat(fullPath)
		if sErr != nil {
			continue
		}
		if cached, ok := c.histFileCache[name]; ok && cached.Size == info.Size() && cached.ModTime.Equal(info.ModTime()) {
			all = append(all, cached.Samples...)
			continue
		}

		f, oErr := os.Open(fullPath)
		if oErr != nil {
			continue
		}
		var parsed []lampParsedSample
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var rec rawLampHistoryLine
			if jErr := json.Unmarshal(line, &rec); jErr != nil {
				continue
			}
			if rec.Kind != "s" || rec.Timestamp <= 0 || rec.Group == "" || rec.Window == "" {
				continue
			}
			// Group format: antigravity:<auth_index>:antigravity:<group_slug>
			parts := strings.Split(rec.Group, ":")
			if len(parts) < 2 || parts[1] == "" {
				continue
			}
			parsed = append(parsed, lampParsedSample{
				AuthIndex: parts[1],
				Window:    rec.Window,
				T:         rec.Timestamp,
				R:         round3(clampPercent(rec.Remaining)),
				X:         rec.Reset,
			})
		}
		_ = f.Close()

		c.histFileCache[name] = cachedLampFile{
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Samples: parsed,
		}
		all = append(all, parsed...)
	}
	return all, nil
}

type lampWinMetaDef struct {
	key             string
	group           string
	label           string
	windowKind      string
	durationSeconds int64
}

var lampWindowMetaByRaw = map[string]lampWinMetaDef{
	"gemini-5h":               {key: "gemini_5h", group: "gemini", label: "Gemini", windowKind: "5h", durationSeconds: 5 * 3600},
	"3p-5h":                   {key: "claude_5h", group: "claude", label: "Claude / GPT", windowKind: "5h", durationSeconds: 5 * 3600},
	"gemini-weekly":           {key: "gemini_weekly", group: "gemini", label: "Gemini", windowKind: "7d", durationSeconds: 7 * 86400},
	"3p-weekly":               {key: "claude_weekly", group: "claude", label: "Claude / GPT", windowKind: "7d", durationSeconds: 7 * 86400},
	"gemini-argon-wtu-weekly": {key: "argon_weekly", group: "argon", label: "Gemini 4 Argon", windowKind: "7d", durationSeconds: 7 * 86400},
}

func lampWindowMetaByKeyMap() map[string]lampWinMetaDef {
	byKey := make(map[string]lampWinMetaDef, len(lampWindowMetaByRaw))
	for _, m := range lampWindowMetaByRaw {
		byKey[m.key] = m
	}
	return byKey
}

type historyMemberRef struct {
	acc          *internalCPAAccount
	member       internalCPAMember
	priorityRank int
}

type taggedLampPoint struct {
	pt           lampHistoryPoint
	memberOrder  int
	active       bool
	priorityRank int
}

func mergeTaggedHistoryPoints(tagged []taggedLampPoint, durationSec int64) []lampHistoryPoint {
	if len(tagged) == 0 {
		return nil
	}
	if len(tagged) == 1 {
		return []lampHistoryPoint{tagged[0].pt}
	}

	sort.SliceStable(tagged, func(i, j int) bool {
		if tagged[i].pt.T != tagged[j].pt.T {
			return tagged[i].pt.T < tagged[j].pt.T
		}
		return tagged[i].priorityRank < tagged[j].priorityRank
	})

	merged := make([]taggedLampPoint, 0, len(tagged))
	for _, cur := range tagged {
		if len(merged) == 0 {
			merged = append(merged, cur)
			continue
		}
		prev := merged[len(merged)-1]

		if cur.memberOrder == prev.memberOrder {
			if cur.pt.T == prev.pt.T {
				merged[len(merged)-1] = cur
			} else {
				merged = append(merged, cur)
			}
			continue
		}

		// Cross-member neighbor arbitration within <= 60s
		if cur.pt.T-prev.pt.T > lampCrossMemberOverlapSec {
			merged = append(merged, cur)
			continue
		}

		prevEff := effectiveResetSec(prev.pt.T, prev.pt.R, prev.pt.X, durationSec)
		curEff := effectiveResetSec(cur.pt.T, cur.pt.R, cur.pt.X, durationSec)
		sameCycle := (prevEff == 0 && curEff == 0) ||
			(prevEff > 0 && curEff > 0 && absInt64(prevEff-curEff) <= lampResetDriftSec)

		if cur.active != prev.active {
			// Active member always beats historical member inside overlap window
			if cur.active {
				merged[len(merged)-1] = cur
			}
			continue
		}

		if sameCycle {
			if cur.active && prev.active {
				// Both active in same cycle: take smaller R conservatively to avoid false upward jump,
				// or newer point when R is equal.
				if cur.pt.R <= prev.pt.R {
					merged[len(merged)-1] = cur
				}
			} else {
				// Both historical in same cycle: higher priorityRank (later config order) wins
				if cur.priorityRank >= prev.priorityRank {
					merged[len(merged)-1] = cur
				}
			}
			continue
		}

		// Different cycles with same active status inside <= 60s
		if (prevEff > 0 && curEff > 0 && curEff < prevEff-lampResetDriftSec) ||
			(prev.pt.X > 0 && cur.pt.X > 0 && cur.pt.X < prev.pt.X-lampResetDriftSec) {
			// cur is lagging behind on an older cycle: drop cur
			continue
		}
		if cur.pt.T == prev.pt.T {
			// Identical timestamp must deduplicate
			if curEff > prevEff+lampResetDriftSec || cur.priorityRank >= prev.priorityRank {
				merged[len(merged)-1] = cur
			}
			continue
		}
		// Genuine forward cycle reset between two samples within 60s: preserve both pre-reset & post-reset
		merged = append(merged, cur)
	}

	out := make([]lampHistoryPoint, len(merged))
	for i, tp := range merged {
		out[i] = tp.pt
	}
	return out
}

func (c *CPACollector) collectHistoryPointsByAccount(accounts []*internalCPAAccount, nowSec int64) map[string]map[string][]lampHistoryPoint {
	collected := make(map[string]map[string][]lampHistoryPoint, len(accounts))
	if len(accounts) == 0 || strings.TrimSpace(c.cfg.LamplighterDir) == "" {
		return collected
	}

	memberByIdx := make(map[string]historyMemberRef, len(accounts)*2)
	for _, acc := range accounts {
		for _, m := range acc.effectiveMembers() {
			idx := strings.ToLower(strings.TrimSpace(m.authIndex))
			if idx == "" {
				continue
			}
			rank := m.configOrder
			if m.active {
				rank += 1_000_000
			}
			memberByIdx[idx] = historyMemberRef{
				acc:          acc,
				member:       m,
				priorityRank: rank,
			}
		}
	}

	histDir := filepath.Join(c.cfg.LamplighterDir, "history")
	samples, _ := c.loadLamplighterHistoryFiles(histDir)
	cutoffSec := nowSec - int64(lampMaxHistoryDays)*86400

	taggedByAcc := make(map[string]map[string][]taggedLampPoint, len(accounts))
	for _, smp := range samples {
		if smp.T < cutoffSec {
			continue
		}
		ref, ok := memberByIdx[strings.ToLower(strings.TrimSpace(smp.AuthIndex))]
		if !ok {
			continue
		}
		if ref.member.sinceSec > 0 && smp.T < ref.member.sinceSec {
			continue
		}
		if ref.member.untilSec > 0 && smp.T > ref.member.untilSec {
			continue
		}
		if smp.Window == "gemini-argon-wtu-weekly" {
			if strings.EqualFold(ref.acc.tier, "Ultra") || !strings.EqualFold(ref.acc.tier, "Pro") {
				continue
			}
		}
		meta, ok := lampWindowMetaByRaw[smp.Window]
		if !ok {
			continue
		}
		if taggedByAcc[ref.acc.publicID] == nil {
			taggedByAcc[ref.acc.publicID] = map[string][]taggedLampPoint{}
		}
		taggedByAcc[ref.acc.publicID][meta.key] = append(taggedByAcc[ref.acc.publicID][meta.key], taggedLampPoint{
			pt: lampHistoryPoint{
				T: smp.T,
				R: smp.R,
				X: smp.X,
			},
			memberOrder:  ref.member.configOrder,
			active:       ref.member.active,
			priorityRank: ref.priorityRank,
		})
	}

	byKey := lampWindowMetaByKeyMap()
	for pubID, winMap := range taggedByAcc {
		collected[pubID] = make(map[string][]lampHistoryPoint, len(winMap))
		for wk, pts := range winMap {
			durSec := byKey[wk].durationSeconds
			collected[pubID][wk] = mergeTaggedHistoryPoints(pts, durSec)
		}
	}
	return collected
}

// reconcileLiveWindowsWithHistory guards real-time snapshot windows and CPAMP forecast bases
// when an unconfirmed premature false-reset glitch (e.g. transient 100% with contradictory or
// unopened reset_at mid-cycle) sits at the very tail of lamplighter state/history.
func reconcileLiveWindowsWithHistory(accounts []*internalCPAAccount, collected map[string]map[string][]lampHistoryPoint, nowSec, nowMs int64) {
	if len(accounts) == 0 || len(collected) == 0 {
		return
	}
	for _, acc := range accounts {
		winHist := collected[acc.publicID]
		if len(winHist) == 0 {
			continue
		}
		for i := range acc.windows {
			w := &acc.windows[i]
			pts := winHist[w.key]
			if len(pts) == 0 || w.durationSeconds <= 0 {
				continue
			}
			obsSec := w.observedAtMs / 1000
			if obsSec <= 0 {
				obsSec = nowSec
			}
			rawResetSec := w.resetAtMs / 1000
			allowAppend := !w.fromPriority || w.priorityResetOrExhausted

			combined := pts
			if allowAppend && obsSec > pts[len(pts)-1].T+30 {
				combined = make([]lampHistoryPoint, len(pts)+1)
				copy(combined, pts)
				combined[len(pts)] = lampHistoryPoint{
					T: obsSec,
					R: round3(clampPercent(w.remainingPercent)),
					X: rawResetSec,
				}
			}
			toSec := nowSec
			if combined[len(combined)-1].T > toSec {
				toSec = combined[len(combined)-1].T
			}
			cleanPts, tailTrimmed := sanitizeHistoryPoints(combined, toSec, w.durationSeconds)
			if !tailTrimmed || len(cleanPts) == 0 {
				continue
			}
			lastGood := cleanPts[len(cleanPts)-1]
			if obsSec > lastGood.T {
				w.remainingPercent = lastGood.R
				w.resetAtMs = lastGood.X * 1000
				w.observedAtMs = lastGood.T * 1000
				w.stale = w.resetAtMs > 0 && w.resetAtMs <= nowMs
				w.fromPriority = false
				w.priorityResetOrExhausted = false
			}
		}
	}
}

func (c *CPACollector) refreshHistoryStore(accounts []*internalCPAAccount, now time.Time) {
	collected := c.collectHistoryPointsByAccount(accounts, now.Unix())
	c.refreshHistoryStoreWithCollected(accounts, collected, now)
}

func (c *CPACollector) refreshHistoryStoreWithCollected(accounts []*internalCPAAccount, collected map[string]map[string][]lampHistoryPoint, now time.Time) {
	nowSec := now.Unix()
	store := &cpaHistoryStore{
		UpdatedAtSec: nowSec,
		Accounts:     make(map[string]*cpaAccountHistoryStore, len(accounts)),
	}
	if len(accounts) == 0 {
		c.histStoreMu.Lock()
		c.histStore = store
		c.histStoreMu.Unlock()
		return
	}

	byKey := lampWindowMetaByKeyMap()
	for _, acc := range accounts {
		store.Accounts[acc.publicID] = &cpaAccountHistoryStore{
			PublicID: acc.publicID,
			Tier:     acc.tier,
			Windows:  map[string]*cpaWindowHistory{},
		}
	}

	for _, acc := range accounts {
		accStore := store.Accounts[acc.publicID]
		liveByKey := make(map[string]internalCPAWindow, len(acc.windows))
		for _, w := range acc.windows {
			liveByKey[w.key] = w
		}

		// Union of live windows + history windows
		winKeys := map[string]struct{}{}
		for k := range liveByKey {
			winKeys[k] = struct{}{}
		}
		for k := range collected[acc.publicID] {
			winKeys[k] = struct{}{}
		}

		for wk := range winKeys {
			meta, ok := byKey[wk]
			if !ok {
				continue
			}
			rawPts := collected[acc.publicID][wk]
			pts := make([]lampHistoryPoint, len(rawPts))
			copy(pts, rawPts)

			wh := &cpaWindowHistory{
				Key:             meta.key,
				Group:           meta.group,
				Label:           meta.label,
				WindowKind:      meta.windowKind,
				DurationSeconds: meta.durationSeconds,
				Points:          pts,
			}

			if lw, hasLive := liveByKey[wk]; hasLive {
				wh.Remaining = round3(clampPercent(lw.remainingPercent))
				wh.RawResetSec = lw.resetAtMs / 1000
				wh.ObservedSec = lw.observedAtMs / 1000
				wh.Stale = lw.stale
				wh.HasPostSampleCheck = lw.hasPostSampleCheck
				wh.PostSampleCostUSD = lw.postSampleCostUSD
				wh.PostSampleTokens = lw.postSampleTokens
				wh.PostSampleRequests = lw.postSampleRequests
				wh.EstimatedRemainingPercent = lw.estimatedRemainingPercent
				if wh.ObservedSec == 0 {
					wh.ObservedSec = nowSec
				}
				if !lw.stale && wh.RawResetSec > nowSec {
					wh.ResetSec = effectiveResetSec(wh.ObservedSec, wh.Remaining, wh.RawResetSec, meta.durationSeconds)
				}
				// Append live state sample if newer than last history point, EXCEPT NEVER append
				// a non-reset / non-exhausted integer priority sample onto a high-precision float .jsonl sequence.
				allowAppend := !lw.fromPriority || len(wh.Points) == 0 || lw.priorityResetOrExhausted
				if allowAppend && wh.ObservedSec > 0 && (len(wh.Points) == 0 || wh.ObservedSec > wh.Points[len(wh.Points)-1].T+30) {
					wh.Points = append(wh.Points, lampHistoryPoint{
						T: wh.ObservedSec,
						R: wh.Remaining,
						X: wh.RawResetSec,
					})
				}
			} else if len(pts) > 0 {
				cleanPts, _ := sanitizeHistoryPoints(pts, nowSec, meta.durationSeconds)
				if len(cleanPts) > 0 {
					last := cleanPts[len(cleanPts)-1]
					wh.Remaining = last.R
					wh.ObservedSec = last.T
					wh.RawResetSec = last.X
					if last.X > nowSec {
						wh.ResetSec = effectiveResetSec(last.T, last.R, last.X, meta.durationSeconds)
					}
				}
			}

			if len(wh.Points) > 0 || wh.ObservedSec > 0 {
				accStore.Windows[wk] = wh
				acc.hasHistory = true
			}
		}
	}

	c.histStoreMu.Lock()
	c.histStore = store
	c.histStoreMu.Unlock()
}

func resolveHistoryRange(windowKind, rangeName string) (normWindow, normRange string, spanSec, bucketSec int64) {
	if windowKind == "7d" {
		normWindow = "7d"
		switch strings.ToLower(strings.TrimSpace(rangeName)) {
		case "24h", "1d":
			return "7d", "24h", 24 * 3600, 0
		case "3d":
			return "7d", "3d", 3 * 86400, 1800
		case "4d":
			return "7d", "4d", 4 * 86400, 1800
		case "7d":
			// 8d span ensures future [now, reset_sec] fits cleanly alongside history
			return "7d", "7d", 8 * 86400, 3600
		case "8d", "":
			return "7d", "8d", 8 * 86400, 3600
		case "14d":
			return "7d", "14d", 15 * 86400, 7200
		case "15d":
			return "7d", "15d", 15 * 86400, 7200
		case "30d", "1mo":
			return "7d", "30d", 30 * 86400, 14400
		default:
			return "7d", "8d", 8 * 86400, 3600
		}
	}
	normWindow = "5h"
	switch strings.ToLower(strings.TrimSpace(rangeName)) {
	case "1h":
		return "5h", "1h", 3600, 0
	case "3h":
		return "5h", "3h", 3 * 3600, 0
	case "6h":
		return "5h", "6h", 6 * 3600, 0
	case "12h":
		return "5h", "12h", 12 * 3600, 0
	case "24h", "":
		return "5h", "24h", 24 * 3600, 0
	default:
		return "5h", "24h", 24 * 3600, 0
	}
}

func (c *CPACollector) GetAccountHistory(accountID, windowKind, rangeName string) (*AntigravityHistoryResponse, bool) {
	c.histStoreMu.RLock()
	store := c.histStore
	c.histStoreMu.RUnlock()
	if store == nil {
		return nil, false
	}
	accStore, ok := store.Accounts[strings.TrimSpace(accountID)]
	if !ok {
		return nil, false
	}

	normWin, normRange, spanSec, bucketSec := resolveHistoryRange(windowKind, rangeName)
	toSec := c.now().Unix()
	if store.UpdatedAtSec > toSec {
		toSec = store.UpdatedAtSec
	}
	fromSec := toSec - spanSec

	var order []string
	if normWin == "7d" {
		order = []string{"gemini_weekly", "claude_weekly", "argon_weekly"}
	} else {
		order = []string{"gemini_5h", "claude_5h"}
	}

	resp := &AntigravityHistoryResponse{
		AccountID:     accStore.PublicID,
		Window:        normWin,
		Range:         normRange,
		FromSec:       fromSec,
		ToSec:         toSec,
		BucketSeconds: bucketSec,
		SampleStepSec: lampDefaultStepSec,
		Series:        make([]AntigravityHistorySeries, 0, len(order)),
	}

	for _, wk := range order {
		wh, exists := accStore.Windows[wk]
		if !exists {
			continue
		}
		cleanPts, tailTrimmed := sanitizeHistoryPoints(wh.Points, toSec, wh.DurationSeconds)
		eff := resolveEffectiveResetTimeline(cleanPts, toSec, wh.DurationSeconds)
		sampled := downsampleHistoryPoints(cleanPts, eff, fromSec, toSec, bucketSec)

		pts := make([][2]float64, len(sampled))
		for i, p := range sampled {
			pts[i] = [2]float64{float64(p.T), p.R}
		}
		cycleResets := extractCycleResets(sampled)
		resets := extractEffectiveResets(cleanPts, eff, fromSec, toSec, wh.DurationSeconds)

		remaining := wh.Remaining
		rawResetSec := wh.RawResetSec
		observedSec := wh.ObservedSec
		resetSec := wh.ResetSec
		allowEstimate := true

		if tailTrimmed && len(cleanPts) > 0 {
			last := cleanPts[len(cleanPts)-1]
			if observedSec > last.T {
				remaining = last.R
				observedSec = last.T
				rawResetSec = last.X
				if last.X > toSec {
					resetSec = effectiveResetSec(last.T, last.R, last.X, wh.DurationSeconds)
				} else {
					resetSec = 0
				}
				allowEstimate = false
			}
		}

		// Re-check effective reset against current time; honor tail-protected timeline if consistent
		if resetSec == 0 && len(cleanPts) > 0 {
			for i := len(cleanPts) - 1; i >= 0; i-- {
				if cleanPts[i].T <= toSec {
					if eff[i] > toSec && (rawResetSec == 0 || absInt64(eff[i]-rawResetSec) <= lampResetDriftSec) {
						resetSec = eff[i]
					}
					break
				}
			}
		}
		if resetSec > 0 && resetSec <= toSec {
			resetSec = 0
		}

		var estPoint []float64
		var postSampleReqs *int64
		if allowEstimate && wh.HasPostSampleCheck && !wh.Stale {
			postSampleReqs = int64Ptr(wh.PostSampleRequests)
			if len(sampled) > 0 {
				lastP := sampled[len(sampled)-1]
				estNowSec := store.UpdatedAtSec
				if estNowSec <= 0 {
					estNowSec = toSec
				}
				if estNowSec > lastP.T+20 && lastP.R > 0 && (resetSec == 0 || estNowSec < resetSec) {
					if wh.EstimatedRemainingPercent != nil && *wh.EstimatedRemainingPercent < lastP.R {
						estPoint = []float64{float64(estNowSec), round3(*wh.EstimatedRemainingPercent)}
					} else if wh.PostSampleRequests == 0 && wh.PostSampleCostUSD == 0 && wh.PostSampleTokens == 0 {
						estPoint = []float64{float64(estNowSec), round3(lastP.R)}
					}
				}
			}
		}

		resp.Series = append(resp.Series, AntigravityHistorySeries{
			Key:                wh.Key,
			Group:              wh.Group,
			Label:              wh.Label,
			DurationSeconds:    wh.DurationSeconds,
			Remaining:          remaining,
			ResetSec:           resetSec,
			RawResetSec:        rawResetSec,
			ObservedSec:        observedSec,
			Points:             pts,
			Resets:             resets,
			CycleResets:        cycleResets,
			EstimatedPoint:     estPoint,
			PostSampleRequests: postSampleReqs,
		})
	}
	return resp, true
}

type resolvedHistoryPoint struct {
	lampHistoryPoint
	Eff int64
}

// sanitizeHistoryPoints purifies a time-ordered sample sequence against transient upstream
// false-reset spikes (e.g. brief 100% glitch with shifted/unopened/missing reset_at that later
// reverts to the original cycle, or an unconfirmed premature false-reset glitch sitting at the
// tail). All decisions depend strictly on sample values/timestamps (never wall-clock elapsed
// time since the last sample) so semantic ETags remain deterministic between samples.
func sanitizeHistoryPoints(pts []lampHistoryPoint, toSec, durationSec int64) ([]lampHistoryPoint, bool) {
	n := 0
	for n < len(pts) && pts[n].T <= toSec {
		n++
	}
	view := pts[:n]
	if len(view) < 2 || durationSec <= 0 {
		out := make([]lampHistoryPoint, len(view))
		copy(out, view)
		return out, false
	}

	maxBurstSpan := int64(lampGlitchMaxSpanSec)
	halfDur := durationSec / 2
	if halfDur < 1800 {
		halfDur = 1800
	}
	if halfDur < maxBurstSpan {
		maxBurstSpan = halfDur
	}

	// Pass 1: Strip sandwiched transient false-reset / spike bursts that revert to the
	// exact same anchored cycle (or original trajectory when reset_at is absent).
	out := make([]lampHistoryPoint, 0, len(view))
	for i := 0; i < len(view); {
		if len(out) == 0 {
			out = append(out, view[i])
			i++
			continue
		}
		prev := out[len(out)-1]
		cur := view[i]
		prevEff := effectiveResetSec(prev.T, prev.R, prev.X, durationSec)
		skipped := false

		if prevEff > 0 {
			xDiverged := cur.X <= 0 || absInt64(cur.X-prev.X) > lampResetDriftSec
			rSpikedEarly := (cur.R-prev.R) >= lampResetJumpPercent && cur.T < prevEff-lampResetDriftSec
			if xDiverged || rSpikedEarly {
				maxJ := i + lampGlitchMaxPoints
				if maxJ >= len(view) {
					maxJ = len(view) - 1
				}
				for j := i + 1; j <= maxJ; j++ {
					if view[j-1].T-view[i].T > maxBurstSpan {
						break
					}
					nxt := view[j]
					nxtEff := effectiveResetSec(nxt.T, nxt.R, nxt.X, durationSec)
					if nxtEff > 0 && absInt64(nxt.X-prev.X) <= lampResetDriftSec {
						allXDiverged := true
						for k := i; k < j; k++ {
							if view[k].X > 0 && absInt64(view[k].X-prev.X) <= lampResetDriftSec {
								allXDiverged = false
								break
							}
						}
						allRSpiked := nxt.R <= prev.R+lampResetJumpPercent
						if allRSpiked {
							for k := i; k < j; k++ {
								if view[k].R-prev.R < lampResetJumpPercent || view[k].R-nxt.R < lampResetJumpPercent {
									allRSpiked = false
									break
								}
							}
						}
						if allXDiverged || allRSpiked {
							i = j
							skipped = true
							break
						}
					}
				}
			}
		} else if prev.X <= 0 && prev.R < 95.0 && cur.R >= 99.999 && cur.X <= 0 {
			maxJ := i + 2
			if maxJ >= len(view) {
				maxJ = len(view) - 1
			}
			for j := i + 1; j <= maxJ; j++ {
				if view[j].T-view[i].T > 1800 {
					break
				}
				nxt := view[j]
				if nxt.X <= 0 && nxt.R <= prev.R+2.0 {
					allFullMissingX := true
					for k := i; k < j; k++ {
						if view[k].X > 0 || view[k].R < 99.999 {
							allFullMissingX = false
							break
						}
					}
					if allFullMissingX {
						i = j
						skipped = true
						break
					}
				}
			}
		}

		if !skipped {
			out = append(out, cur)
			i++
		}
	}

	// Pass 2: Guard against an unconfirmed premature false-reset glitch sitting at the tail
	// (before recovery arrives). Real on-time resets, sleep/wake resets, real early resets with
	// valid full-cycle reset_at & consumption, and sustained (>= 10m or >= 3 samples) early
	// resets are never suppressed.
	tailTrimmed := false
	maxPrematureLag := durationSec / 10
	if maxPrematureLag < 3600 {
		maxPrematureLag = 3600
	}
	unopenedEarlyMargin := durationSec / 20
	if unopenedEarlyMargin < 900 {
		unopenedEarlyMargin = 900
	}

	maxTail := lampTailUnconfirmedPoints
	if maxTail > len(out)-1 {
		maxTail = len(out) - 1
	}
	for k := maxTail; k >= 1; k-- {
		split := len(out) - k
		anchor := out[split-1]
		tail := out[split:]
		anchorEff := effectiveResetSec(anchor.T, anchor.R, anchor.X, durationSec)
		if anchorEff <= 0 || anchor.R >= 99.999 {
			continue
		}
		if tail[0].T >= anchorEff-2*lampResetDriftSec {
			continue
		}
		if tail[len(tail)-1].T-tail[0].T >= lampTailConfirmSpanSec {
			continue
		}

		// Signature T1: Premature jump whose reset_at contradicts a fresh full-duration cycle
		// (missing reset_at, still pointing to old cycle, or far shorter than a full cycle).
		t1 := true
		for _, p := range tail {
			jumped := p.R >= 99.999 || (p.R-anchor.R) >= lampResetJumpPercent
			contradictsReset := p.X <= 0 ||
				absInt64(p.X-anchorEff) <= lampResetDriftSec ||
				(p.X-p.T) < durationSec-maxPrematureLag
			if !jumped || !contradictsReset {
				t1 = false
				break
			}
		}

		// Signature T2: Substantially premature unconfirmed unopened sliding 100% burst.
		t2 := tail[0].T < anchorEff-unopenedEarlyMargin
		if t2 {
			for _, p := range tail {
				if p.R < 99.999 || effectiveResetSec(p.T, p.R, p.X, durationSec) != 0 {
					t2 = false
					break
				}
			}
		}

		if t1 || t2 {
			out = out[:split]
			tailTrimmed = true
			break
		}
	}

	return out, tailTrimmed
}

func resolveEffectiveResetTimeline(pts []lampHistoryPoint, toSec, durationSec int64) []int64 {
	eff := make([]int64, len(pts))
	if len(pts) == 0 || durationSec <= 0 {
		return eff
	}

	var prevEff int64
	for i, p := range pts {
		if p.T > toSec {
			break
		}
		ex := effectiveResetSec(p.T, p.R, p.X, durationSec)

		// Multi-step forward lookahead:
		// If a 100% sample sits right after a reset (within 120s of full duration), scan all
		// consecutive samples keeping the same anchored reset timestamp (within drift). If any
		// sample starts consuming (< 99.999) or stays anchored > 2*drift without sliding forward,
		// confirm p.X as an anchored effective reset timestamp.
		if ex == 0 && p.X > 0 {
			for j := i + 1; j < len(pts) && pts[j].T <= toSec; j++ {
				nxt := pts[j]
				if nxt.X <= 0 || absInt64(nxt.X-p.X) > lampResetDriftSec {
					break
				}
				if nxt.R < 99.999 || (nxt.T-p.T) > lampResetDriftSec*2 {
					ex = p.X
					break
				}
			}
		}

		// Tail fresh-reset protection:
		// Near the tail (within 2*drift of toSec), if a prior anchored cycle exists and p.X
		// stepped forward by one cycle duration (or continues that newly confirmed tail cycle),
		// confirm p.X directly to prevent 1~2 minute flicker to 0.
		if ex == 0 && p.X > 0 && prevEff > 0 && toSec-p.T <= lampResetDriftSec*2 {
			if absInt64(p.X-prevEff-durationSec) <= lampResetDriftSec || absInt64(p.X-prevEff) <= lampResetDriftSec {
				ex = p.X
			}
		}

		eff[i] = ex
		prevEff = ex
	}

	// Single-point transient unopened glitch filter:
	// Smooth isolated eff[i] == 0 sandwiched by identical anchored cycles.
	for i := 1; i+1 < len(pts); i++ {
		if pts[i].T > toSec || pts[i+1].T > toSec {
			break
		}
		if eff[i] == 0 && eff[i-1] > 0 && eff[i+1] > 0 && absInt64(eff[i-1]-eff[i+1]) <= lampResetDriftSec {
			eff[i] = eff[i-1]
		}
	}

	return eff
}

func isCycleReset(prev, cur lampHistoryPoint, prevEff, curEff int64) bool {
	// Explicit non-reset exclusions:
	// 1. Opening an unopened 100% sliding window on first consumption
	if prevEff == 0 && curEff > 0 && prev.R >= 99.999 {
		return false
	}
	// 2. Full idle window releasing back to unopened sliding window
	if prevEff > 0 && curEff == 0 && prev.R >= 99.999 {
		return false
	}
	// Condition A: anchored cycle advanced to a later reset timestamp
	if prevEff > 0 && curEff > 0 && curEff > prevEff+lampResetDriftSec {
		return true
	}
	// Condition B: consumed anchored cycle reset into unopened 100% state
	if prevEff > 0 && curEff == 0 && prev.R < 99.999 && cur.R >= 99.999 {
		return true
	}
	// Condition C: fallback when reset timestamp is missing or unchanged on a sharp jump
	if cur.R-prev.R >= lampResetJumpPercent {
		return true
	}
	return false
}

func extractCycleResets(sampled []resolvedHistoryPoint) []int64 {
	if len(sampled) < 2 {
		return nil
	}
	var out []int64
	for i := 1; i < len(sampled); i++ {
		if isCycleReset(sampled[i-1].lampHistoryPoint, sampled[i].lampHistoryPoint, sampled[i-1].Eff, sampled[i].Eff) {
			out = append(out, sampled[i].T)
		}
	}
	return out
}

func extractEffectiveResets(pts []lampHistoryPoint, eff []int64, fromSec, toSec, durationSec int64) [][2]int64 {
	if len(pts) == 0 || durationSec <= 0 {
		return [][2]int64{}
	}
	if len(eff) != len(pts) {
		eff = resolveEffectiveResetTimeline(pts, toSec, durationSec)
	}
	scanFrom := fromSec - durationSec
	var transitions [][2]int64
	var lastX int64
	hasLast := false

	for i, p := range pts {
		if p.T > toSec {
			break
		}
		if p.T < scanFrom {
			continue
		}
		ex := eff[i]
		changed := false
		if !hasLast {
			changed = true
		} else if (ex == 0) != (lastX == 0) {
			changed = true
		} else if ex > 0 && absInt64(ex-lastX) > lampResetDriftSec {
			changed = true
		}
		if changed {
			transitions = append(transitions, [2]int64{p.T, ex})
			lastX = ex
			hasLast = true
		}
	}

	if len(transitions) == 0 {
		return [][2]int64{}
	}
	// Keep the last transition at or before fromSec (for active cycle baseline) plus all after fromSec
	startIdx := 0
	for i, tr := range transitions {
		if tr[0] <= fromSec {
			startIdx = i
		} else {
			break
		}
	}
	out := make([][2]int64, len(transitions)-startIdx)
	copy(out, transitions[startIdx:])
	return out
}

func downsampleHistoryPoints(pts []lampHistoryPoint, eff []int64, fromSec, toSec, bucketSec int64) []resolvedHistoryPoint {
	if len(pts) == 0 {
		return []resolvedHistoryPoint{}
	}
	maxLeadGap := bucketSec
	if maxLeadGap < lampDefaultStepSec {
		maxLeadGap = lampDefaultStepSec
	}
	maxLeadGap *= 4

	var lead *resolvedHistoryPoint
	var inRange []resolvedHistoryPoint
	for i := range pts {
		p := pts[i]
		if p.T > toSec {
			break
		}
		var ex int64
		if i < len(eff) {
			ex = eff[i]
		}
		rp := resolvedHistoryPoint{lampHistoryPoint: p, Eff: ex}
		if p.T < fromSec {
			cp := rp
			lead = &cp
			continue
		}
		inRange = append(inRange, rp)
	}

	var slice []resolvedHistoryPoint
	if lead != nil && fromSec-lead.T <= maxLeadGap {
		slice = make([]resolvedHistoryPoint, 0, len(inRange)+1)
		slice = append(slice, *lead)
		slice = append(slice, inRange...)
	} else {
		slice = inRange
	}
	if len(slice) == 0 {
		return []resolvedHistoryPoint{}
	}

	if bucketSec <= 0 {
		return slice
	}

	// Reset-preserving time-bucket downsampling:
	// Within each bucket keep the lowest remaining point, BUT flush immediately
	// before & after any cycle reset (resolved via timeline + isCycleReset) so micro-reset
	// pre-reset lows and post-reset 100% peaks are always preserved.
	out := make([]resolvedHistoryPoint, 0, len(slice)/2+4)
	curBucket := slice[0].T / bucketSec
	bucketMin := slice[0]
	prev := slice[0]

	appendPoint := func(p resolvedHistoryPoint) {
		if len(out) > 0 && out[len(out)-1].T == p.T {
			out[len(out)-1] = p
			return
		}
		out = append(out, p)
	}

	for i := 1; i < len(slice); i++ {
		p := slice[i]
		if isCycleReset(prev.lampHistoryPoint, p.lampHistoryPoint, prev.Eff, p.Eff) {
			appendPoint(bucketMin)
			if prev.T != bucketMin.T {
				appendPoint(prev)
			}
			appendPoint(p)
			curBucket = p.T / bucketSec
			bucketMin = p
			prev = p
			continue
		}

		b := p.T / bucketSec
		if b != curBucket {
			appendPoint(bucketMin)
			curBucket = b
			bucketMin = p
		} else if p.R <= bucketMin.R {
			bucketMin = p
		}
		prev = p
	}
	appendPoint(bucketMin)
	// Always preserve the very last raw sample accurately
	last := slice[len(slice)-1]
	if last.T != bucketMin.T {
		appendPoint(last)
	}
	return out
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func (c *CPACollector) doCPAMPJSON(ctx context.Context, method, path, adminKey string, reqBody any, dst any) (int, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(b)
	}
	url := strings.TrimRight(c.cfg.CPAMPBaseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+adminKey)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("cpamp http %d", resp.StatusCode)
	}
	if dst != nil {
		if err := json.Unmarshal(raw, dst); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (c *CPACollector) fetchCPAMPAuthFiles(ctx context.Context, adminKey string) ([]cpampAuthFile, int, error) {
	var resp cpampAuthFilesResp
	code, err := c.doCPAMPJSON(ctx, http.MethodGet, "/v0/management/auth-files", adminKey, nil, &resp)
	if err != nil {
		return nil, code, err
	}
	return resp.Files, code, nil
}

func extractAccountStatTotals(item cpampAccountStatItem) (reqs, succ, fail, tokens int64, cost float64, lastSeenMs int64) {
	reqs = item.Calls
	if reqs <= 0 && item.Requests > 0 {
		reqs = item.Requests
	}
	succ = item.SuccessCalls
	fail = item.FailureCalls
	tokens = item.TotalTokens
	cost = item.Cost
	lastSeenMs = item.LastSeenMs
	if reqs <= 0 && (succ > 0 || fail > 0) {
		reqs = succ + fail
	}
	if len(item.Models) > 0 {
		var mReqs, mSucc, mFail, mTok int64
		var mCost float64
		for _, m := range item.Models {
			nm := extractNormalizedModelMetrics(m, nil)
			mReqs += nm.requests
			mSucc += nm.succCalls
			mFail += nm.failCalls
			mTok += nm.totalTok
			mCost += nm.cost
		}
		if reqs == 0 && tokens == 0 && cost == 0 {
			reqs = mReqs
			succ = mSucc
			fail = mFail
			tokens = mTok
			cost = mCost
		} else {
			if succ == 0 && fail == 0 && (mSucc > 0 || mFail > 0) {
				succ = mSucc
				fail = mFail
			}
			if tokens == 0 && mTok > 0 {
				tokens = mTok
			}
			if cost == 0 && mCost > 0 {
				cost = mCost
			}
		}
	}
	if succ < 0 {
		succ = 0
	}
	if fail < 0 {
		fail = 0
	}
	if reqs < 0 {
		reqs = 0
	}
	if tokens < 0 {
		tokens = 0
	}
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		cost = 0
	}
	return reqs, succ, fail, tokens, cost, lastSeenMs
}

func (c *CPACollector) enrichHistory(ctx context.Context, adminKey string, accounts []*internalCPAAccount) (int, error) {
	nowMs := c.now().UnixMilli()
	if nowMs < 2 {
		nowMs = 2
	}

	req := cpampHistoryReq{
		Accounts: make([]cpampAccountTarget, 0, len(accounts)),
		CatchUp:  false,
	}
	byTargetRow := make(map[string]*internalCPAAccount, len(accounts))

	type slicePlan struct {
		rangeKey       analyticsRangeKey
		targets        []analyticsMatchMember
		idxSet         map[string]struct{}
		missingAuthIdx bool
	}
	slicePlans := map[analyticsRangeKey]*slicePlan{}
	resolvedEmpty := map[*internalCPAAccount]bool{}

	for _, acc := range accounts {
		members := acc.effectiveMembers()
		isSingleUngrouped := acc.groupID == "" && len(members) == 1
		for mi, m := range members {
			if acc.groupScope == historyGroupScopeCycle && !m.active {
				continue
			}
			if !m.hasTimeSlice() {
				rowKey := acc.rowKey
				if !isSingleUngrouped {
					rowKey = fmt.Sprintf("%s|m%d", acc.rowKey, mi)
				}
				byTargetRow[rowKey] = acc
				req.Accounts = append(req.Accounts, cpampAccountTarget{
					RowKey:                rowKey,
					AccountSnapshot:       m.email,
					AuthLabelSnapshot:     m.label,
					AuthFileSnapshot:      m.fileName,
					AuthProviderSnapshot:  m.provider,
					AuthProjectIDSnapshot: m.projectID,
					AuthIndex:             m.authIndex,
					Source:                m.fileName,
				})
				continue
			}

			// Anti-pollution rule: any member with since/until MUST use monitoring/analytics
			// strictly sliced to [sinceMs, untilMs], never whole-account account-history.
			lo, hi, ok := intersectMemberRangeMs(1, nowMs, m)
			if !ok {
				resolvedEmpty[acc] = true
				continue
			}
			rk := normalizeAnalyticsRange(lo, hi)
			p := slicePlans[rk]
			if p == nil {
				p = &slicePlan{rangeKey: rk, idxSet: map[string]struct{}{}}
				slicePlans[rk] = p
			}
			p.targets = append(p.targets, analyticsMatchMember{
				accountKey: accountCacheKey(acc),
				acc:        acc,
				member:     m,
			})
			if idx := strings.TrimSpace(m.authIndex); idx != "" {
				p.idxSet[idx] = struct{}{}
			} else {
				p.missingAuthIdx = true
			}
		}
	}

	var histResp cpampHistoryResp
	lastCode := http.StatusOK
	if len(req.Accounts) > 0 {
		code, err := c.doCPAMPJSON(ctx, http.MethodPost, "/v0/management/monitoring/account-history", adminKey, req, &histResp)
		lastCode = code
		if err != nil {
			return code, err
		}
	}

	type sliceOutcome struct {
		resp *cpampAnalyticsResp
		code int
		err  error
	}
	sliceOutcomes := make(map[analyticsRangeKey]sliceOutcome, len(slicePlans))
	if len(slicePlans) > 0 {
		var outMu sync.Mutex
		sem := make(chan struct{}, 6)
		var wg sync.WaitGroup
		for _, plan := range slicePlans {
			var idxs []string
			if !plan.missingAuthIdx && len(plan.idxSet) > 0 {
				idxs = make([]string, 0, len(plan.idxSet))
				for idx := range plan.idxSet {
					idxs = append(idxs, idx)
				}
				sort.Strings(idxs)
			}
			rk := plan.rangeKey
			wg.Add(1)
			go func(k analyticsRangeKey, authIdxs []string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				resp, code, err := c.fetchCPAMPAnalytics(ctx, adminKey, k.fromMs, k.toMs, authIdxs)
				outMu.Lock()
				sliceOutcomes[k] = sliceOutcome{resp: resp, code: code, err: err}
				outMu.Unlock()
			}(rk, idxs)
		}
		wg.Wait()

		for _, o := range sliceOutcomes {
			if o.err != nil {
				return o.code, o.err
			}
			lastCode = o.code
		}
	}

	type accHistAgg struct {
		available         bool
		itemCount         int
		singleSuccessRate *float64
		totalRequests     int64
		successCalls      int64
		failureCalls      int64
		totalTokens       int64
		totalCost         float64
		latestReqAtMs     int64
		bars              []AntigravityRecentBar
	}
	aggByAcc := make(map[*internalCPAAccount]*accHistAgg, len(accounts))
	ensureAgg := func(acc *internalCPAAccount) *accHistAgg {
		a := aggByAcc[acc]
		if a == nil {
			a = &accHistAgg{}
			aggByAcc[acc] = a
		}
		return a
	}

	for acc := range resolvedEmpty {
		ensureAgg(acc).available = true
	}

	for _, item := range histResp.Items {
		acc, ok := byTargetRow[item.RowKey]
		if !ok {
			continue
		}
		agg := ensureAgg(acc)
		agg.available = true
		agg.itemCount++
		agg.totalRequests += item.TotalRequests
		succ := item.SuccessCalls
		fail := item.FailureCalls
		if succ == 0 && fail == 0 && item.SuccessRate != nil && item.TotalRequests > 0 {
			sr := *item.SuccessRate
			if sr >= 0 && sr <= 1.0 {
				sr = sr * 100.0
			}
			succ = int64(math.Round(clampPercent(sr) / 100.0 * float64(item.TotalRequests)))
			fail = item.TotalRequests - succ
			if fail < 0 {
				fail = 0
			}
		}
		agg.successCalls += succ
		agg.failureCalls += fail
		agg.totalTokens += item.TotalTokens
		agg.totalCost += item.TotalCost
		if item.SuccessRate != nil {
			sr := *item.SuccessRate
			if sr >= 0 && sr <= 1.0 && (item.TotalRequests > 0 || sr > 0) {
				sr = sr * 100.0
			}
			agg.singleSuccessRate = floatPtr(round2(clampPercent(sr)))
		}

		for _, rr := range item.RecentRequests {
			okReq := isRecentRequestOK(rr)
			ts := rr.TimestampMs
			if ts == 0 && rr.Timestamp > 0 {
				if rr.Timestamp < 1e12 {
					ts = rr.Timestamp * 1000
				} else {
					ts = rr.Timestamp
				}
			}
			agg.bars = append(agg.bars, AntigravityRecentBar{
				OK:          okReq,
				TimestampMs: ts,
				StatusCode:  rr.StatusCode,
			})
			if ts > agg.latestReqAtMs {
				agg.latestReqAtMs = ts
			}
		}
		if item.LatestRequest != nil {
			ts := item.LatestRequest.TimestampMs
			if ts == 0 && item.LatestRequest.Timestamp > 0 {
				if item.LatestRequest.Timestamp < 1e12 {
					ts = item.LatestRequest.Timestamp * 1000
				} else {
					ts = item.LatestRequest.Timestamp
				}
			}
			if ts > agg.latestReqAtMs {
				agg.latestReqAtMs = ts
			}
		}
	}

	for rk, plan := range slicePlans {
		for _, tgt := range plan.targets {
			ensureAgg(tgt.acc).available = true
		}
		out := sliceOutcomes[rk]
		if out.resp == nil {
			continue
		}
		matcher := buildAnalyticsMemberMatcher(plan.targets)
		for _, item := range out.resp.AccountStats {
			matched := matcher(item)
			if matched == nil || matched.acc == nil {
				continue
			}
			reqs, succ, fail, toks, cost, seenMs := extractAccountStatTotals(item)
			agg := ensureAgg(matched.acc)
			agg.available = true
			agg.itemCount++
			agg.totalRequests += reqs
			agg.successCalls += succ
			agg.failureCalls += fail
			agg.totalTokens += toks
			agg.totalCost += cost
			if seenMs > agg.latestReqAtMs {
				agg.latestReqAtMs = seenMs
			}
		}
	}

	for _, acc := range accounts {
		agg := aggByAcc[acc]
		if agg == nil || !agg.available {
			continue
		}
		h := AntigravityAccountHistory{
			Available:         true,
			TotalRequests:     agg.totalRequests,
			SuccessCalls:      agg.successCalls,
			FailureCalls:      agg.failureCalls,
			TotalTokens:       agg.totalTokens,
			TotalCost:         round2(agg.totalCost),
			LatestRequestAtMs: agg.latestReqAtMs,
		}
		if agg.itemCount == 1 && agg.singleSuccessRate != nil {
			h.SuccessRate = agg.singleSuccessRate
		} else if agg.totalRequests > 0 {
			h.SuccessRate = floatPtr(round2(clampPercent(float64(agg.successCalls) / float64(agg.totalRequests) * 100.0)))
		}

		bars := agg.bars
		if len(bars) > 1 && bars[0].TimestampMs > 0 && bars[len(bars)-1].TimestampMs > 0 {
			sort.SliceStable(bars, func(i, j int) bool {
				return bars[i].TimestampMs < bars[j].TimestampMs
			})
		}
		if len(bars) > 24 {
			bars = bars[len(bars)-24:]
		}
		var okCnt, failCnt int
		for _, b := range bars {
			if b.OK {
				okCnt++
			} else {
				failCnt++
			}
		}
		if len(bars) > 0 && h.LatestRequestAtMs == 0 {
			h.LatestRequestAtMs = bars[len(bars)-1].TimestampMs
		}
		if !acc.hasRecentBuckets {
			h.RecentBars = bars
		}
		h.RecentSuccessCount = okCnt
		h.RecentFailureCount = failCnt
		if len(bars) > 0 {
			h.RecentSuccessRate = floatPtr(round2(float64(okCnt) / float64(len(bars)) * 100.0))
		}
		acc.history = h
	}
	return lastCode, nil
}

func isRecentRequestOK(rr cpampRecentRequest) bool {
	if rr.Failed != nil {
		return !*rr.Failed
	}
	if rr.Success != nil {
		return *rr.Success
	}
	if rr.OK != nil {
		return *rr.OK
	}
	if rr.StatusCode > 0 {
		return rr.StatusCode >= 200 && rr.StatusCode < 400
	}
	s := strings.ToLower(strings.TrimSpace(rr.Status))
	if s != "" {
		return s == "ok" || s == "success" || s == "succeeded" || s == "completed"
	}
	return true
}

const (
	minQuotaForecastUsedPct   = 0.5
	nearExhaustedRemainingPct = 1.5
	fbCacheMaxAge             = 2 * time.Hour
)

func (c *CPACollector) getCachedForecastBase(key forecastBaseCacheKey) (cpampWindowUsageItem, bool) {
	c.fbCacheMu.Lock()
	defer c.fbCacheMu.Unlock()
	if c.fbCache == nil {
		return cpampWindowUsageItem{}, false
	}
	ent, ok := c.fbCache[key]
	if !ok {
		return cpampWindowUsageItem{}, false
	}
	if c.now().Sub(ent.CachedAt) > fbCacheMaxAge {
		delete(c.fbCache, key)
		return cpampWindowUsageItem{}, false
	}
	return ent.Item, true
}

func (c *CPACollector) setCachedForecastBase(key forecastBaseCacheKey, item cpampWindowUsageItem, now time.Time) {
	c.fbCacheMu.Lock()
	defer c.fbCacheMu.Unlock()
	if c.fbCache == nil {
		c.fbCache = map[forecastBaseCacheKey]cachedForecastBase{}
	}
	// Periodically prune old entries when cache grows
	if len(c.fbCache) > 256 {
		for k, v := range c.fbCache {
			if now.Sub(v.CachedAt) > fbCacheMaxAge {
				delete(c.fbCache, k)
			}
		}
	}
	c.fbCache[key] = cachedForecastBase{
		Item:     item,
		CachedAt: now,
	}
}

func (c *CPACollector) enrichWindowUsage(ctx context.Context, adminKey string, accounts []*internalCPAAccount, nowMs int64) (int, error) {
	return c.enrichWindowUsageWithSig(ctx, adminKey, accounts, nowMs, "")
}

func (c *CPACollector) enrichWindowUsageWithSig(ctx context.Context, adminKey string, accounts []*internalCPAAccount, nowMs int64, groupsSig string) (int, error) {
	var mainTargets []cpampWindowTarget
	var forecastBaseTargets []cpampWindowTarget

	type fbTargetMeta struct {
		cacheKey forecastBaseCacheKey
		usedPct  float64
	}
	mainReqToGroup := map[string]string{} // reqKey -> "rowKey|winKey|kind"
	fbReqToGroup := map[string]string{}   // reqKey -> "rowKey|winKey|forecast_base"
	fbMetaByGroup := map[string]fbTargetMeta{}
	cachedFBResults := map[string]cpampWindowUsageItem{}
	winBounds := map[string][2]int64{} // "rowKey|winKey" -> [winStartMs, curToMs]

	for _, acc := range accounts {
		accountKey := accountCacheKey(acc)
		members := acc.effectiveMembers()
		isGrouped := acc.groupID != "" || len(members) > 1

		for i := range acc.windows {
			w := &acc.windows[i]
			if w.modelScopeKey == "" || w.resetAtMs <= 0 || w.durationSeconds <= 0 {
				continue
			}
			durMs := w.durationSeconds * 1000
			winStartMs := w.resetAtMs - durMs
			if winStartMs <= 0 {
				continue
			}
			scope := &cpampModelScope{
				Kind:     "family",
				Key:      w.modelScopeKey,
				Complete: true,
			}

			curToMs := nowMs
			if w.resetAtMs < curToMs {
				curToMs = w.resetAtMs
			}
			winBounds[fmt.Sprintf("%s|%s", acc.rowKey, w.key)] = [2]int64{winStartMs, curToMs}

			appendMemberTargets := func(dst *[]cpampWindowTarget, reqMap map[string]string, kind, period string, fromMs, toMs int64) int {
				groupKey := fmt.Sprintf("%s|%s|%s", acc.rowKey, w.key, kind)
				added := 0
				for mi, m := range members {
					if isGrouped && (strings.TrimSpace(m.authIndex) == "" || strings.TrimSpace(m.fileName) == "") {
						continue
					}
					lo, hi, ok := intersectMemberRangeMs(fromMs, toMs, m)
					if !ok {
						continue
					}
					reqKey := groupKey
					if isGrouped {
						reqKey = fmt.Sprintf("%s|m%d|%s|%s", acc.rowKey, mi, w.key, kind)
					}
					*dst = append(*dst, cpampWindowTarget{
						RequestKey:            reqKey,
						RowKey:                acc.rowKey,
						WindowKey:             w.key,
						ProviderWindowID:      w.providerWindowID,
						Period:                period,
						FromMs:                lo,
						ToMs:                  hi,
						ModelScope:            scope,
						AccountSnapshot:       m.email,
						AuthLabelSnapshot:     m.label,
						AuthFileSnapshot:      m.fileName,
						AuthProviderSnapshot:  m.provider,
						AuthProjectIDSnapshot: m.projectID,
						AuthIndex:             m.authIndex,
						Source:                m.fileName,
					})
					reqMap[reqKey] = groupKey
					added++
				}
				return added
			}

			if winStartMs < curToMs {
				appendMemberTargets(&mainTargets, mainReqToGroup, "current", "current", winStartMs, curToMs)

				// Separate forecast_base window [winStartMs, observedAtMs] so post-sample requests do not inflate forecast.
				// Since [winStartMs, observedAtMs] is immutable between 15m lamplighter samples (for a given groupsSig),
				// serve from memory cache when available.
				if w.observedAtMs > winStartMs && w.observedAtMs < curToMs {
					fbGroupKey := fmt.Sprintf("%s|%s|forecast_base", acc.rowKey, w.key)
					cacheKey := forecastBaseCacheKey{
						AccountKey:   accountKey,
						WindowKey:    w.key,
						WinStartMs:   winStartMs,
						ObservedAtMs: w.observedAtMs,
						GroupsSig:    groupsSig,
					}
					if cachedItem, ok := c.getCachedForecastBase(cacheKey); ok {
						cachedItem.RequestKey = fbGroupKey
						cachedFBResults[fbGroupKey] = cachedItem
					} else {
						if added := appendMemberTargets(&forecastBaseTargets, fbReqToGroup, "forecast_base", "current", winStartMs, w.observedAtMs); added > 0 {
							fbMetaByGroup[fbGroupKey] = fbTargetMeta{
								cacheKey: cacheKey,
								usedPct:  100.0 - w.remainingPercent,
							}
						}
					}
				}
			}

			prevStartMs := winStartMs - durMs
			if prevStartMs > 0 {
				appendMemberTargets(&mainTargets, mainReqToGroup, "previous", "previous", prevStartMs, winStartMs)
			}
		}
	}

	if len(mainTargets) == 0 && len(forecastBaseTargets) == 0 {
		return http.StatusOK, nil
	}

	results := make(map[string]cpampWindowUsageItem, len(mainTargets)+len(cachedFBResults)+len(forecastBaseTargets))
	accumulateWindowItems := func(items []cpampWindowUsageItem, reqToGroup map[string]string, dst map[string]cpampWindowUsageItem) {
		for _, it := range items {
			if it.RequestKey == "" {
				continue
			}
			gk, ok := reqToGroup[it.RequestKey]
			if !ok {
				continue
			}
			validScope := it.Matched && (it.ScopeMatchStatus == "" || it.ScopeMatchStatus == "complete")
			if !validScope {
				continue
			}
			agg, exists := dst[gk]
			if !exists {
				agg = cpampWindowUsageItem{
					RequestKey:       gk,
					RowKey:           it.RowKey,
					WindowKey:        it.WindowKey,
					ProviderWindowID: it.ProviderWindowID,
					Period:           it.Period,
					Matched:          true,
					ScopeMatchStatus: "complete",
				}
			}
			agg.TotalRequests += it.TotalRequests
			agg.TotalTokens += it.TotalTokens
			agg.TotalCost += it.TotalCost
			if it.LastSeenMs > agg.LastSeenMs {
				agg.LastSeenMs = it.LastSeenMs
			}
			dst[gk] = agg
		}
	}

	code := http.StatusOK
	if len(mainTargets) > 0 {
		var mainResp cpampWindowUsageResp
		var err error
		code, err = c.doCPAMPJSON(ctx, http.MethodPost, "/v0/management/monitoring/account-window-usage", adminKey, cpampWindowUsageReq{Windows: mainTargets}, &mainResp)
		if err != nil {
			return code, err
		}
		accumulateWindowItems(mainResp.Items, mainReqToGroup, results)
	}
	for k, it := range cachedFBResults {
		results[k] = it
	}

	if len(forecastBaseTargets) > 0 {
		var fbResp cpampWindowUsageResp
		if _, fbErr := c.doCPAMPJSON(ctx, http.MethodPost, "/v0/management/monitoring/account-window-usage", adminKey, cpampWindowUsageReq{Windows: forecastBaseTargets}, &fbResp); fbErr == nil {
			now := c.now()
			fbAgg := make(map[string]cpampWindowUsageItem, len(fbMetaByGroup))
			accumulateWindowItems(fbResp.Items, fbReqToGroup, fbAgg)
			for gk, agg := range fbAgg {
				results[gk] = agg
				if meta, ok := fbMetaByGroup[gk]; ok {
					hasUsage := agg.TotalRequests > 0 || agg.TotalTokens > 0 || agg.TotalCost > 0
					// Avoid freezing an all-zero base when meaningful quota was already consumed (CPAMP catch-up guard).
					if agg.Matched && (hasUsage || meta.usedPct <= 0.1) {
						c.setCachedForecastBase(meta.cacheKey, agg, now)
					}
				}
			}
		}
	}

	// Apply window usage, robust forecast, post-sample delta & dynamic estimated remaining %
	for _, acc := range accounts {
		for i := range acc.windows {
			w := &acc.windows[i]
			var curPtr, fbPtr, prevPtr *cpampWindowUsageItem
			if cur, ok := results[fmt.Sprintf("%s|%s|current", acc.rowKey, w.key)]; ok {
				cp := cur
				curPtr = &cp
				if cp.Matched && cp.LastSeenMs > acc.maxWindowLastSeenMs {
					acc.maxWindowLastSeenMs = cp.LastSeenMs
				}
			}
			if fb, ok := results[fmt.Sprintf("%s|%s|forecast_base", acc.rowKey, w.key)]; ok {
				cp := fb
				fbPtr = &cp
			}
			if prev, ok := results[fmt.Sprintf("%s|%s|previous", acc.rowKey, w.key)]; ok {
				cp := prev
				prevPtr = &cp
			}
			bounds := winBounds[fmt.Sprintf("%s|%s", acc.rowKey, w.key)]
			applyWindowUsageForecast(w, curPtr, fbPtr, prevPtr, bounds[0], bounds[1])
		}
	}

	return code, nil
}

func applyWindowUsageForecast(w *internalCPAWindow, cur, fb, prev *cpampWindowUsageItem, winStartMs, curToMs int64) {
	curValid := cur != nil && cur.Matched && (cur.ScopeMatchStatus == "" || cur.ScopeMatchStatus == "complete")
	fbValid := fb != nil && fb.Matched && (fb.ScopeMatchStatus == "" || fb.ScopeMatchStatus == "complete")
	prevValid := prev != nil && prev.Matched && (prev.ScopeMatchStatus == "" || prev.ScopeMatchStatus == "complete") && (prev.TotalCost >= 0.01 || prev.TotalTokens >= 1000)

	if curValid {
		w.currentRequests = cur.TotalRequests
		w.currentTokens = cur.TotalTokens
		w.currentCost = cur.TotalCost
		w.hasCurrentUsage = cur.TotalRequests > 0 || cur.TotalTokens > 0 || cur.TotalCost > 0
	}

	// Determine forecast base (prefer observedAtMs slice to avoid inflating forecast)
	var base *cpampWindowUsageItem
	if fbValid {
		fbCopy := *fb
		base = &fbCopy
	} else if curValid {
		if w.observedAtMs == 0 || (curToMs > 0 && w.observedAtMs >= curToMs) || cur.LastSeenMs == 0 || cur.LastSeenMs <= w.observedAtMs {
			curCopy := *cur
			base = &curCopy
		}
	}

	// Compute real-time post-sample deltas (since observed_at_ms)
	if curValid {
		if fbValid {
			w.hasPostSampleCheck = true
			if dc := cur.TotalCost - fb.TotalCost; dc > 0 {
				w.postSampleCostUSD = dc
			}
			if dt := cur.TotalTokens - fb.TotalTokens; dt > 0 {
				w.postSampleTokens = dt
			}
			if dr := cur.TotalRequests - fb.TotalRequests; dr > 0 {
				w.postSampleRequests = dr
			}
		} else if (curToMs > 0 && w.observedAtMs >= curToMs) || cur.TotalRequests == 0 || (w.observedAtMs > 0 && cur.LastSeenMs > 0 && cur.LastSeenMs <= w.observedAtMs) {
			w.hasPostSampleCheck = true
		} else if w.observedAtMs > 0 && winStartMs > 0 && w.observedAtMs <= winStartMs && w.remainingPercent >= 99.999 {
			w.hasPostSampleCheck = true
			if cur.TotalCost > 0 {
				w.postSampleCostUSD = cur.TotalCost
			}
			if cur.TotalTokens > 0 {
				w.postSampleTokens = cur.TotalTokens
			}
			if cur.TotalRequests > 0 {
				w.postSampleRequests = cur.TotalRequests
			}
		}
	}

	tryPreviousForecast := func() bool {
		if !prevValid {
			return false
		}
		estTokens := prev.TotalTokens
		estCost := round2(prev.TotalCost)
		if !curValid || (estTokens >= cur.TotalTokens && estCost+1e-9 >= round2(cur.TotalCost)) {
			w.hasForecast = true
			w.forecastBasis = "previous"
			w.forecastTokens = estTokens
			w.forecastCost = estCost
			return true
		}
		return false
	}

	usedPct := 100.0 - w.remainingPercent
	baseHasUsage := base != nil && (base.TotalRequests > 0 || base.TotalTokens > 0 || base.TotalCost > 0)

	if !w.stale {
		if usedPct >= minQuotaForecastUsedPct && usedPct <= 100 && baseHasUsage {
			multiplier := 100.0 / usedPct
			rawEstTokens := int64(math.Round(float64(base.TotalTokens) * multiplier))
			rawEstCost := round2(base.TotalCost * multiplier)
			curExceedsEst := curValid && (round2(cur.TotalCost) > rawEstCost+1e-9 || cur.TotalTokens > rawEstTokens)

			if !curExceedsEst {
				w.hasForecast = true
				w.forecastBasis = "quota"
				w.forecastTokens = rawEstTokens
				w.forecastCost = rawEstCost
			} else if w.remainingPercent <= nearExhaustedRemainingPct {
				// Only apply lower-bound clamp max(est, cur) when near exhaustion (<= 1.5% left)
				estTokens := rawEstTokens
				if cur.TotalTokens > estTokens {
					estTokens = cur.TotalTokens
				}
				estCost := rawEstCost
				if round2(cur.TotalCost) > estCost {
					estCost = round2(cur.TotalCost)
				}
				w.hasForecast = true
				w.forecastBasis = "quota"
				w.forecastTokens = estTokens
				w.forecastCost = estCost
			} else {
				// Avoid self-contradictory "99% left · used $80 · full $80": fall back to previous if reasonable, else omit
				tryPreviousForecast()
			}
		} else {
			// When usedPct < 0.5% (or base has no usage yet), avoid noisy extrapolation and fall back to previous
			tryPreviousForecast()
		}
	}

	// Dynamic post-sample remaining percentage estimate
	if !w.stale && w.remainingPercent > 0 && (w.postSampleCostUSD > 0 || w.postSampleTokens > 0) {
		var fullCost float64
		var fullTokens int64
		if w.hasForecast && w.forecastBasis == "quota" && usedPct >= minQuotaForecastUsedPct && (w.forecastCost > 0 || w.forecastTokens > 0) {
			fullCost = w.forecastCost
			fullTokens = w.forecastTokens
		} else if prevValid {
			fullCost = prev.TotalCost
			fullTokens = prev.TotalTokens
		}

		var deltaPct float64
		if w.postSampleCostUSD > 0 && fullCost > 0 {
			deltaPct = (w.postSampleCostUSD / fullCost) * 100.0
		} else if w.postSampleTokens > 0 && fullTokens > 0 {
			deltaPct = (float64(w.postSampleTokens) / float64(fullTokens)) * 100.0
		}

		if deltaPct > 0 {
			estRem := w.remainingPercent - deltaPct
			if estRem < 0 {
				estRem = 0
			}
			if estRem > w.remainingPercent {
				estRem = w.remainingPercent
			}
			w.estimatedRemainingPercent = floatPtr(round3(estRem))
		}
	}
}

func parseRawStringOrInt(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return strconv.FormatInt(n, 10)
	}
	return ""
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func accountCacheKey(acc *internalCPAAccount) string {
	if acc.groupID != "" {
		return "group:" + acc.groupID
	}
	if idx := strings.TrimSpace(acc.authIndex); idx != "" {
		return idx
	}
	return acc.publicID
}

func buildAccountsSignature(accounts []*internalCPAAccount, groupsSig string) string {
	keys := make([]string, 0, len(accounts))
	for _, acc := range accounts {
		keys = append(keys, acc.publicID+":"+accountCacheKey(acc))
	}
	sort.Strings(keys)
	sig := strings.Join(keys, ",")
	if groupsSig != "" {
		sig += "|g:" + groupsSig
	}
	return sig
}

func normalizeCPAMPSourceKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.LastIndexAny(s, "/\\"); idx >= 0 {
		s = s[idx+1:]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func extractModelCacheReadTokens(m cpampAccountModelStat) int64 {
	var cr int64
	if m.CacheReadTokens > 0 {
		cr += m.CacheReadTokens
	}
	if m.CachedTokens > 0 {
		cr += m.CachedTokens
	}
	if cr > 0 {
		return cr
	}
	if m.CacheHitTokens > 0 {
		return m.CacheHitTokens
	}
	return 0
}

func normalizeModelPrices(raw map[string]cpampModelPrice) map[string]modelPriceEntry {
	out := make(map[string]modelPriceEntry, len(raw))
	for name, p := range raw {
		norm := strings.ToLower(strings.TrimSpace(name))
		if norm == "" {
			continue
		}
		if math.IsNaN(p.Prompt) || math.IsInf(p.Prompt, 0) || p.Prompt <= 0 {
			continue
		}
		var cacheRead float64
		var hasCacheRead bool
		if p.CacheRead != nil {
			cacheRead = *p.CacheRead
			hasCacheRead = true
		} else if p.CacheReadSnake != nil {
			cacheRead = *p.CacheReadSnake
			hasCacheRead = true
		} else if p.Cache != nil {
			if *p.Cache > 0 || (p.CacheConfigured != nil && *p.CacheConfigured) || (p.CacheReadConfigured != nil && *p.CacheReadConfigured) {
				cacheRead = *p.Cache
				hasCacheRead = true
			}
		}
		if !hasCacheRead || math.IsNaN(cacheRead) || math.IsInf(cacheRead, 0) || cacheRead < 0 {
			continue
		}
		out[norm] = modelPriceEntry{
			prompt:    p.Prompt,
			cacheRead: cacheRead,
		}
	}
	return out
}

func lookupModelPrice(prices map[string]modelPriceEntry, model string) (modelPriceEntry, bool) {
	if len(prices) == 0 {
		return modelPriceEntry{}, false
	}
	norm := strings.ToLower(strings.TrimSpace(model))
	if norm == "" {
		return modelPriceEntry{}, false
	}
	pe, ok := prices[norm]
	return pe, ok
}

func (c *CPACollector) getModelPrices(ctx context.Context, adminKey string, now time.Time) map[string]modelPriceEntry {
	c.priceCacheMu.Lock()
	cached := c.priceCache
	cachedAt := c.priceCacheAt
	c.priceCacheMu.Unlock()

	if cached != nil && !cachedAt.IsZero() {
		age := now.Sub(cachedAt)
		if age >= 0 && age < modelPricesCacheTTL {
			return cached
		}
	}

	var resp cpampModelPricesResp
	code, err := c.doCPAMPJSON(ctx, http.MethodGet, "/v0/management/model-prices", adminKey, nil, &resp)
	if err != nil {
		log.Printf("[cpa] model-prices warning (status=%d)", code)
		if cached != nil {
			return cached
		}
		return nil
	}

	parsed := normalizeModelPrices(resp.Prices)
	c.priceCacheMu.Lock()
	c.priceCache = parsed
	c.priceCacheAt = now
	c.priceCacheMu.Unlock()
	return parsed
}

func (c *CPACollector) fetchCPAMPAnalytics(ctx context.Context, adminKey string, fromMs, toMs int64, authIndices []string) (*cpampAnalyticsResp, int, error) {
	if fromMs < 1 {
		fromMs = 1
	}
	if toMs < fromMs {
		toMs = fromMs
	}
	req := cpampAnalyticsReq{
		FromMs: fromMs,
		ToMs:   toMs,
		Include: cpampAnalyticsInclude{
			AccountStats: true,
		},
		Filters: cpampAnalyticsFilters{
			Providers:   []string{"antigravity"},
			AuthIndices: authIndices,
		},
	}
	var resp cpampAnalyticsResp
	code, err := c.doCPAMPJSON(ctx, http.MethodPost, "/v0/management/monitoring/analytics", adminKey, req, &resp)
	if err != nil {
		return nil, code, err
	}
	return &resp, code, nil
}

func cloneModelUsageSlice(src []AntigravityModelUsage) []AntigravityModelUsage {
	if len(src) == 0 {
		return nil
	}
	out := make([]AntigravityModelUsage, len(src))
	for i, item := range src {
		item.CacheHitRate = cloneFloatPtr(item.CacheHitRate)
		out[i] = item
	}
	return out
}

type modelUsageAgg struct {
	requests     int64
	successCalls int64
	failureCalls int64
	totalTokens  int64
	cost         float64
	inputTokens  int64
	cachedTokens int64
	savedCost    float64
}

type accountCacheAgg struct {
	inputTokens  int64
	cachedTokens int64
	savedCost    float64
	lastSeenMs   int64
	models       map[string]*modelUsageAgg
}

type analyticsMatchMember struct {
	memberKey  string
	accountKey string
	acc        *internalCPAAccount
	member     internalCPAMember
}

func buildAnalyticsMemberMatcher(members []analyticsMatchMember) func(cpampAccountStatItem) *analyticsMatchMember {
	byAuthIdx := make(map[string]*analyticsMatchMember, len(members))
	bySource := make(map[string]*analyticsMatchMember, len(members)*2)
	sourceCollision := map[string]bool{}
	bySnap := make(map[string]*analyticsMatchMember, len(members)*2)
	snapCollision := map[string]bool{}

	addUnique := func(m map[string]*analyticsMatchMember, col map[string]bool, key string, entry *analyticsMatchMember) {
		if key == "" {
			return
		}
		if col[key] {
			return
		}
		if prev, exists := m[key]; exists && prev.memberKey != entry.memberKey {
			delete(m, key)
			col[key] = true
			return
		}
		m[key] = entry
	}

	copied := make([]analyticsMatchMember, len(members))
	copy(copied, members)
	for i := range copied {
		entry := &copied[i]
		if entry.memberKey == "" {
			entry.memberKey = fmt.Sprintf("%s|m%d|%s", entry.accountKey, entry.member.configOrder, strings.ToLower(strings.TrimSpace(entry.member.authIndex)))
		}
		if idx := strings.ToLower(strings.TrimSpace(entry.member.authIndex)); idx != "" {
			byAuthIdx[idx] = entry
		}
		if src := normalizeCPAMPSourceKey(entry.member.fileName); src != "" {
			addUnique(bySource, sourceCollision, src, entry)
			if stem := strings.TrimSuffix(src, ".json"); stem != src && stem != "" {
				addUnique(bySource, sourceCollision, stem, entry)
			}
		}
		if email := strings.ToLower(strings.TrimSpace(entry.member.email)); email != "" {
			addUnique(bySnap, snapCollision, email, entry)
		}
		if label := strings.ToLower(strings.TrimSpace(entry.member.label)); label != "" {
			addUnique(bySnap, snapCollision, label, entry)
		}
	}

	return func(item cpampAccountStatItem) *analyticsMatchMember {
		if prov := strings.ToLower(strings.TrimSpace(item.AuthProviderSnapshot)); prov != "" && prov != "antigravity" {
			return nil
		}
		hasExplicitID := false
		for _, rawIdx := range item.AuthIndices {
			if idx := strings.ToLower(parseRawStringOrInt(rawIdx)); idx != "" {
				hasExplicitID = true
				if entry, ok := byAuthIdx[idx]; ok {
					return entry
				}
			}
		}
		for _, rawSrc := range item.Sources {
			if src := normalizeCPAMPSourceKey(rawSrc); src != "" {
				hasExplicitID = true
				if entry, ok := bySource[src]; ok {
					return entry
				}
				if stem := strings.TrimSuffix(src, ".json"); stem != src && stem != "" {
					if entry, ok := bySource[stem]; ok {
						return entry
					}
				}
			}
		}
		// Never fall back to email/label when explicit credential identifiers were present and did not match a target member.
		if hasExplicitID {
			return nil
		}
		if snap := strings.ToLower(strings.TrimSpace(item.AccountSnapshot)); snap != "" {
			if entry, ok := bySnap[snap]; ok {
				return entry
			}
		}
		if lbl := strings.ToLower(strings.TrimSpace(item.AuthLabelSnapshot)); lbl != "" {
			if entry, ok := bySnap[lbl]; ok {
				return entry
			}
		}
		return nil
	}
}

func accumulateModelUsage(dst map[string]*modelUsageAgg, model string, reqs, succ, fail, totalTok, inputTok, effCached int64, cost, savedCost float64) {
	agg := dst[model]
	if agg == nil {
		agg = &modelUsageAgg{}
		dst[model] = agg
	}
	agg.requests += reqs
	agg.successCalls += succ
	agg.failureCalls += fail
	agg.totalTokens += totalTok
	agg.cost += cost
	agg.inputTokens += inputTok
	agg.cachedTokens += effCached
	agg.savedCost += savedCost
}

func finalizeModelUsageList(byModel map[string]*modelUsageAgg) []AntigravityModelUsage {
	if len(byModel) == 0 {
		return nil
	}
	out := make([]AntigravityModelUsage, 0, len(byModel))
	for model, agg := range byModel {
		if agg == nil {
			continue
		}
		if agg.requests <= 0 && agg.totalTokens <= 0 {
			continue
		}
		var hitRate *float64
		if agg.inputTokens > 0 {
			cached := agg.cachedTokens
			if cached < 0 {
				cached = 0
			}
			if cached > agg.inputTokens {
				cached = agg.inputTokens
			}
			hitRate = floatPtr(round2(clampPercent(float64(cached) * 100.0 / float64(agg.inputTokens))))
		}
		cost := 0.0
		if agg.cost > 0 && !math.IsNaN(agg.cost) && !math.IsInf(agg.cost, 0) {
			cost = round2(agg.cost)
		}
		saved := 0.0
		if agg.savedCost > 0 && !math.IsNaN(agg.savedCost) && !math.IsInf(agg.savedCost, 0) {
			saved = round2(agg.savedCost)
		}
		out = append(out, AntigravityModelUsage{
			Model:          model,
			Requests:       agg.requests,
			SuccessCalls:   agg.successCalls,
			FailureCalls:   agg.failureCalls,
			TotalTokens:    agg.totalTokens,
			Cost:           cost,
			CacheHitRate:   hitRate,
			CacheSavedCost: saved,
		})
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		return out[i].Model < out[j].Model
	})
	return out
}

type normalizedModelMetrics struct {
	normModel  string
	requests   int64
	succCalls  int64
	failCalls  int64
	totalTok   int64
	inputTok   int64
	effCached  int64
	cost       float64
	savedCost  float64
}

func extractNormalizedModelMetrics(m cpampAccountModelStat, prices map[string]modelPriceEntry) normalizedModelMetrics {
	mIn := m.InputTokens
	if mIn < 0 {
		mIn = 0
	}
	mCached := extractModelCacheReadTokens(m)
	mEffCached := mCached
	if mIn > 0 && mEffCached > mIn {
		mEffCached = mIn
	}
	var mSaved float64
	if mEffCached > 0 && len(prices) > 0 {
		if pe, ok := lookupModelPrice(prices, m.Model); ok && pe.prompt > pe.cacheRead {
			mSaved = float64(mEffCached) * (pe.prompt - pe.cacheRead) / 1_000_000.0
		}
	}

	normModel := strings.ToLower(strings.TrimSpace(m.Model))
	mReqs := m.Calls
	if mReqs < 0 {
		mReqs = 0
	}
	mSucc := m.SuccessCalls
	if mSucc < 0 {
		mSucc = 0
	}
	mFail := m.FailureCalls
	if mFail < 0 {
		mFail = 0
	}
	if mReqs == 0 && m.Requests > 0 {
		mReqs = m.Requests
	}
	if mReqs == 0 && (mSucc > 0 || mFail > 0) {
		mReqs = mSucc + mFail
	}
	mTotalTok := m.TotalTokens
	if mTotalTok < 0 {
		mTotalTok = 0
	}
	mCost := m.Cost
	if math.IsNaN(mCost) || math.IsInf(mCost, 0) || mCost < 0 {
		mCost = 0
	}
	return normalizedModelMetrics{
		normModel: normModel,
		requests:  mReqs,
		succCalls: mSucc,
		failCalls: mFail,
		totalTok:  mTotalTok,
		inputTok:  mIn,
		effCached: mEffCached,
		cost:      mCost,
		savedCost: mSaved,
	}
}

func windowPeriodKind(w internalCPAWindow) string {
	switch w.key {
	case "gemini_5h", "claude_5h":
		return "5h"
	case "gemini_weekly", "claude_weekly", "argon_weekly":
		return "7d"
	}
	if w.durationSeconds == 5*3600 {
		return "5h"
	}
	if w.durationSeconds == 7*86400 {
		return "7d"
	}
	return ""
}

func classifyAntigravityModelGroup(normModel string) string {
	if normModel == "" {
		return ""
	}
	if strings.Contains(normModel, "argon") {
		return "argon"
	}
	if strings.Contains(normModel, "claude") ||
		strings.Contains(normModel, "anthropic") ||
		strings.Contains(normModel, "gpt") ||
		strings.Contains(normModel, "openai") ||
		strings.Contains(normModel, "oss") ||
		normModel == "o1" || strings.HasPrefix(normModel, "o1-") ||
		normModel == "o3" || strings.HasPrefix(normModel, "o3-") ||
		normModel == "o4" || strings.HasPrefix(normModel, "o4-") {
		return "claude"
	}
	if strings.Contains(normModel, "gemini") ||
		strings.Contains(normModel, "imagen") ||
		strings.Contains(normModel, "veo") ||
		strings.Contains(normModel, "gemma") ||
		strings.Contains(normModel, "nano-banana") {
		return "gemini"
	}
	return ""
}

func matchesAntigravityWindowGroup(normModel, winGroup string, accHasArgon bool) bool {
	modelGrp := classifyAntigravityModelGroup(normModel)
	if modelGrp == "" {
		return false
	}
	switch winGroup {
	case "argon":
		return modelGrp == "argon"
	case "gemini":
		return modelGrp == "gemini" || (modelGrp == "argon" && !accHasArgon)
	case "claude":
		return modelGrp == "claude"
	default:
		return false
	}
}

// resolveActiveWindowCycleBounds derives the active cycle bounds [cycleStartMs, toMs]
// aligned with enrichWindowUsage and effectiveResetSec. Expired/stale or dormant/unopened
// 100% windows return active=false so their cycle model usage stays strictly 0.
func resolveActiveWindowCycleBounds(w internalCPAWindow, nowMs int64) (int64, int64, bool) {
	if w.resetAtMs <= 0 || w.durationSeconds <= 0 {
		return 0, 0, false
	}
	if w.stale || w.resetAtMs <= nowMs {
		return 0, 0, false
	}
	durMs := w.durationSeconds * 1000
	winStartMs := w.resetAtMs - durMs
	if winStartMs <= 0 {
		return 0, 0, false
	}
	curToMs := nowMs
	if w.resetAtMs < curToMs {
		curToMs = w.resetAtMs
	}
	if winStartMs >= curToMs {
		return 0, 0, false
	}

	hasUsage := w.hasCurrentUsage || w.currentRequests > 0 || w.currentTokens > 0 || w.currentCost > 0
	if w.remainingPercent >= 99.999 && !hasUsage {
		// If enrichWindowUsage already confirmed zero usage in this 100% window, treat as dormant.
		if w.hasPostSampleCheck {
			return 0, 0, false
		}
		// Otherwise (scope-less windows such as Pro argon_weekly, or when window usage check was skipped),
		// treat unopened sliding 100% windows as dormant.
		obsSec := w.observedAtMs / 1000
		if obsSec <= 0 {
			obsSec = nowMs / 1000
		}
		if effectiveResetSec(obsSec, w.remainingPercent, w.resetAtMs/1000, w.durationSeconds) == 0 {
			return 0, 0, false
		}
	}
	return winStartMs, curToMs, true
}

type analyticsRangeKey struct {
	fromMs int64
	toMs   int64
}

func normalizeAnalyticsRange(fromMs, toMs int64) analyticsRangeKey {
	if fromMs < 1 {
		fromMs = 1
	}
	if toMs < fromMs {
		toMs = fromMs
	}
	return analyticsRangeKey{fromMs: fromMs, toMs: toMs}
}

type memberRangeTarget struct {
	match    analyticsMatchMember
	rangeKey analyticsRangeKey
}

type activeWindowCycleTarget struct {
	match     analyticsMatchMember
	windowKey string
	kind      string // "5h" | "7d"
	group     string // "gemini" | "claude" | "argon"
	accHasArg bool
	rangeKey  analyticsRangeKey
}

func makeAnalyticsMatchMember(acc *internalCPAAccount, m internalCPAMember) analyticsMatchMember {
	accKey := accountCacheKey(acc)
	return analyticsMatchMember{
		memberKey:  fmt.Sprintf("%s|m%d|%s", accKey, m.configOrder, strings.ToLower(strings.TrimSpace(m.authIndex))),
		accountKey: accKey,
		acc:        acc,
		member:     m,
	}
}

func collectActiveWindowCycleTargets(accounts []*internalCPAAccount, nowMs int64) ([]activeWindowCycleTarget, string) {
	var targets []activeWindowCycleTarget
	var sigParts []string

	for _, acc := range accounts {
		accHasArgon := false
		for _, w := range acc.windows {
			if w.group == "argon" {
				accHasArgon = true
				break
			}
		}
		accKey := accountCacheKey(acc)
		members := acc.effectiveMembers()
		for _, w := range acc.windows {
			kind := windowPeriodKind(w)
			if kind == "" {
				continue
			}
			fromMs, toMs, active := resolveActiveWindowCycleBounds(w, nowMs)
			if !active {
				continue
			}
			baseRK := normalizeAnalyticsRange(fromMs, toMs)
			// Signature keys ONLY on cycle start (fromMs), never wall-clock toMs,
			// so idle 15s polls hit cache and keep semantic ETag / 304 byte-stable.
			sigParts = append(sigParts, fmt.Sprintf("%s|%s|%d", accKey, w.key, baseRK.fromMs))

			// Both scope "all" and "cycle" merge all group members for active 5h/7d cycles,
			// strictly clipped by each member's [sinceMs, untilMs].
			for _, m := range members {
				lo, hi, ok := intersectMemberRangeMs(baseRK.fromMs, baseRK.toMs, m)
				if !ok {
					continue
				}
				targets = append(targets, activeWindowCycleTarget{
					match:     makeAnalyticsMatchMember(acc, m),
					windowKey: w.key,
					kind:      kind,
					group:     w.group,
					accHasArg: accHasArgon,
					rangeKey:  normalizeAnalyticsRange(lo, hi),
				})
			}
		}
	}
	sort.Strings(sigParts)
	return targets, strings.Join(sigParts, ",")
}

func aggregateMemberRangeCacheStats(
	targets []memberRangeTarget,
	queryResults map[analyticsRangeKey]*cpampAnalyticsResp,
	prices map[string]modelPriceEntry,
) (map[string]accountCacheAgg, map[string]*modelUsageAgg, int64) {
	out := make(map[string]accountCacheAgg)
	poolModels := map[string]*modelUsageAgg{}
	if len(targets) == 0 {
		return out, poolModels, 0
	}

	targetsByRange := make(map[analyticsRangeKey][]analyticsMatchMember)
	for _, t := range targets {
		targetsByRange[t.rangeKey] = append(targetsByRange[t.rangeKey], t.match)
	}

	var maxSeen int64
	for rk, rkMembers := range targetsByRange {
		resp := queryResults[rk]
		if resp == nil {
			continue
		}
		// Match strictly against ONLY the members assigned to this exact [fromMs, toMs] range
		// so a wider range response can never pull in a time-sliced member's pre-since history.
		matcher := buildAnalyticsMemberMatcher(rkMembers)
		for _, item := range resp.AccountStats {
			matched := matcher(item)
			if matched == nil {
				continue
			}
			key := matched.accountKey
			cur := out[key]
			if cur.models == nil {
				cur.models = map[string]*modelUsageAgg{}
			}

			itemIn := item.InputTokens
			if itemIn < 0 {
				itemIn = 0
			}
			var itemCached int64
			if item.CacheReadTokens > 0 {
				itemCached += item.CacheReadTokens
			}
			if item.CachedTokens > 0 {
				itemCached += item.CachedTokens
			}

			var modelsIn, modelsCached int64
			var itemSaved float64
			for _, m := range item.Models {
				nm := extractNormalizedModelMetrics(m, prices)
				modelsIn += nm.inputTok
				modelsCached += nm.effCached
				itemSaved += nm.savedCost

				if nm.normModel == "" {
					continue
				}
				accumulateModelUsage(cur.models, nm.normModel, nm.requests, nm.succCalls, nm.failCalls, nm.totalTok, nm.inputTok, nm.effCached, nm.cost, nm.savedCost)
				accumulateModelUsage(poolModels, nm.normModel, nm.requests, nm.succCalls, nm.failCalls, nm.totalTok, nm.inputTok, nm.effCached, nm.cost, nm.savedCost)
			}

			if itemIn == 0 && modelsIn > 0 {
				itemIn = modelsIn
			}
			if itemCached == 0 && modelsCached > 0 {
				itemCached = modelsCached
			}

			cur.inputTokens += itemIn
			cur.cachedTokens += itemCached
			cur.savedCost += itemSaved
			if item.LastSeenMs > cur.lastSeenMs {
				cur.lastSeenMs = item.LastSeenMs
			}
			if item.LastSeenMs > maxSeen {
				maxSeen = item.LastSeenMs
			}
			out[key] = cur
		}
	}
	return out, poolModels, maxSeen
}

func aggregateWindowCycleModels(
	targets []activeWindowCycleTarget,
	queryResults map[analyticsRangeKey]*cpampAnalyticsResp,
	prices map[string]modelPriceEntry,
) (map[string]map[string]*modelUsageAgg, map[string]*modelUsageAgg, int64) {
	accModels := make(map[string]map[string]*modelUsageAgg)
	poolModels := map[string]*modelUsageAgg{}
	if len(targets) == 0 {
		return accModels, poolModels, 0
	}

	var maxSeen int64

	// Group targets by rangeKey so each response's account_stats is scanned once.
	targetsByRange := make(map[analyticsRangeKey][]activeWindowCycleTarget)
	for _, t := range targets {
		targetsByRange[t.rangeKey] = append(targetsByRange[t.rangeKey], t)
	}

	for rk, rkTargets := range targetsByRange {
		resp := queryResults[rk]
		if resp == nil {
			continue
		}
		byMemberKey := make(map[string][]activeWindowCycleTarget, len(rkTargets))
		uniqueMembers := make([]analyticsMatchMember, 0, len(rkTargets))
		for _, t := range rkTargets {
			if _, exists := byMemberKey[t.match.memberKey]; !exists {
				uniqueMembers = append(uniqueMembers, t.match)
			}
			byMemberKey[t.match.memberKey] = append(byMemberKey[t.match.memberKey], t)
		}
		matcher := buildAnalyticsMemberMatcher(uniqueMembers)

		for _, item := range resp.AccountStats {
			matched := matcher(item)
			if matched == nil {
				continue
			}
			memTgts := byMemberKey[matched.memberKey]
			if len(memTgts) == 0 {
				continue
			}
			if item.LastSeenMs > maxSeen {
				maxSeen = item.LastSeenMs
			}
			key := matched.accountKey
			dstAcc := accModels[key]
			if dstAcc == nil {
				dstAcc = map[string]*modelUsageAgg{}
				accModels[key] = dstAcc
			}

			for _, m := range item.Models {
				nm := extractNormalizedModelMetrics(m, prices)
				if nm.normModel == "" {
					continue
				}
				matchedBucket := false
				for _, t := range memTgts {
					if matchesAntigravityWindowGroup(nm.normModel, t.group, t.accHasArg) {
						matchedBucket = true
						break
					}
				}
				if !matchedBucket {
					continue
				}
				accumulateModelUsage(dstAcc, nm.normModel, nm.requests, nm.succCalls, nm.failCalls, nm.totalTok, nm.inputTok, nm.effCached, nm.cost, nm.savedCost)
				accumulateModelUsage(poolModels, nm.normModel, nm.requests, nm.succCalls, nm.failCalls, nm.totalTok, nm.inputTok, nm.effCached, nm.cost, nm.savedCost)
			}
		}
	}
	return accModels, poolModels, maxSeen
}

func finalizeCacheAgg(agg accountCacheAgg) (inputTokens, cachedTokens int64, rate *float64, savedCost float64) {
	if agg.inputTokens > 0 {
		inputTokens = agg.inputTokens
		cachedTokens = agg.cachedTokens
		if cachedTokens < 0 {
			cachedTokens = 0
		}
		if cachedTokens > inputTokens {
			cachedTokens = inputTokens
		}
		rate = floatPtr(round2(clampPercent(float64(cachedTokens) / float64(inputTokens) * 100.0)))
	}
	if agg.savedCost > 0 && !math.IsNaN(agg.savedCost) && !math.IsInf(agg.savedCost, 0) {
		savedCost = round2(agg.savedCost)
	}
	return inputTokens, cachedTokens, rate, savedCost
}

func applyCachedAccountCacheStats(accounts []*internalCPAAccount, byKey map[string]cachedAccountCacheStats) {
	if len(byKey) == 0 {
		return
	}
	includePerAccountModels := len(accounts) > 1
	for _, acc := range accounts {
		st, ok := byKey[accountCacheKey(acc)]
		if !ok {
			continue
		}
		acc.history.InputTokens = st.InputTokens
		acc.history.CachedTokens = st.CachedTokens
		acc.history.CacheHitRate = cloneFloatPtr(st.CacheHitRate)
		acc.history.CacheSavedCost = st.CacheSavedCost
		acc.history.InputTokens24h = st.InputTokens24h
		acc.history.CachedTokens24h = st.CachedTokens24h
		acc.history.CacheHitRate24h = cloneFloatPtr(st.CacheHitRate24h)
		acc.history.CacheSavedCost24h = st.CacheSavedCost24h
		if includePerAccountModels {
			acc.history.ModelUsage = cloneModelUsageSlice(st.ModelUsage)
			acc.history.ModelUsage24h = cloneModelUsageSlice(st.ModelUsage24h)
			acc.history.ModelUsage5h = cloneModelUsageSlice(st.ModelUsage5h)
			acc.history.ModelUsage7d = cloneModelUsageSlice(st.ModelUsage7d)
		} else {
			acc.history.ModelUsage = nil
			acc.history.ModelUsage24h = nil
			acc.history.ModelUsage5h = nil
			acc.history.ModelUsage7d = nil
		}
	}
}

func (c *CPACollector) enrichCacheAnalytics(ctx context.Context, adminKey string, accounts []*internalCPAAccount, now time.Time) poolModelUsageResult {
	return c.enrichCacheAnalyticsWithSig(ctx, adminKey, accounts, now, "")
}

func (c *CPACollector) enrichCacheAnalyticsWithSig(ctx context.Context, adminKey string, accounts []*internalCPAAccount, now time.Time, groupsSig string) poolModelUsageResult {
	if len(accounts) == 0 || adminKey == "" {
		return poolModelUsageResult{}
	}

	nowMs := now.UnixMilli()
	if nowMs < 2 {
		nowMs = 2
	}

	accountsSig := buildAccountsSignature(accounts, groupsSig)
	cycleTargets, windowCyclesSig := collectActiveWindowCycleTargets(accounts, nowMs)

	var currentMaxLatestReqMs, currentTotalReq int64
	for _, acc := range accounts {
		if acc.history.LatestRequestAtMs > currentMaxLatestReqMs {
			currentMaxLatestReqMs = acc.history.LatestRequestAtMs
		}
		if acc.maxWindowLastSeenMs > currentMaxLatestReqMs {
			currentMaxLatestReqMs = acc.maxWindowLastSeenMs
		}
		currentTotalReq += acc.history.TotalRequests
	}

	c.analyticsCacheMu.Lock()
	cached := c.analyticsCache
	c.analyticsCacheMu.Unlock()

	needRefresh := false
	hasNewTraffic := false
	cyclesChanged := false
	if cached == nil || cached.accountsSig != accountsSig {
		needRefresh = true
		cyclesChanged = true
	} else {
		cyclesChanged = cached.windowCyclesSig != windowCyclesSig
		hasNewTraffic = currentMaxLatestReqMs > cached.maxLatestReqMs || currentTotalReq > cached.totalRequests
		age := now.Sub(cached.fetchedAt)
		if cyclesChanged || age < 0 {
			needRefresh = true
		} else if hasNewTraffic && age >= analyticsMinRefreshGap {
			needRefresh = true
		} else if age >= analyticsIdleRefreshTTL {
			needRefresh = true
		}
	}

	if !needRefresh {
		applyCachedAccountCacheStats(accounts, cached.byAccountKey)
		return poolModelUsageResult{
			All:   cloneModelUsageSlice(cached.poolModelUsage),
			H24:   cloneModelUsageSlice(cached.poolModelUsage24),
			Win5h: cloneModelUsageSlice(cached.poolModelUsage5h),
			Win7d: cloneModelUsageSlice(cached.poolModelUsage7d),
		}
	}

	alignedNowMs := (nowMs / analyticsWindowAlignMs) * analyticsWindowAlignMs
	var allToMs, win24hFromMs, win24hToMs int64
	if cached != nil && cached.accountsSig == accountsSig && !hasNewTraffic && !cyclesChanged && alignedNowMs > 1 {
		// Idle 5-minute refresh: align 24h bounds to 5m boundary so semantic ETag remains stable across polls.
		allToMs = nowMs
		win24hToMs = alignedNowMs
		win24hFromMs = alignedNowMs - 24*3600*1000
	} else {
		// Initial fetch, account/cycle change, or new traffic: capture up to nowMs with 5m-aligned 24h start.
		allToMs = nowMs
		win24hToMs = nowMs
		win24hFromMs = ((nowMs - 24*3600*1000) / analyticsWindowAlignMs) * analyticsWindowAlignMs
	}
	if win24hFromMs < 1 {
		win24hFromMs = 1
	}
	if win24hToMs <= win24hFromMs {
		win24hToMs = win24hFromMs + 1
	}

	// Build member-level clipped targets for all-time & 24h respecting group scope ("all" vs "cycle")
	// and each member's [sinceMs, untilMs] anti-pollution slice.
	var allTargets, h24Targets []memberRangeTarget
	for _, acc := range accounts {
		for _, m := range acc.effectiveMembers() {
			if acc.groupScope == historyGroupScopeCycle && !m.active {
				continue
			}
			mm := makeAnalyticsMatchMember(acc, m)
			if lo, hi, ok := intersectMemberRangeMs(1, allToMs, m); ok {
				allTargets = append(allTargets, memberRangeTarget{
					match:    mm,
					rangeKey: normalizeAnalyticsRange(lo, hi),
				})
			}
			if lo, hi, ok := intersectMemberRangeMs(win24hFromMs, win24hToMs, m); ok {
				h24Targets = append(h24Targets, memberRangeTarget{
					match:    mm,
					rangeKey: normalizeAnalyticsRange(lo, hi),
				})
			}
		}
	}

	// Deduplicate all CPAMP monitoring/analytics requests by normalized [from_ms, to_ms],
	// collecting the exact auth_indices required for each range so narrower member slices
	// always execute in their own isolated range while identical ranges share one query.
	type queryPlan struct {
		key            analyticsRangeKey
		idxSet         map[string]struct{}
		missingAuthIdx bool
	}
	plans := make(map[analyticsRangeKey]*queryPlan, 4+len(cycleTargets))
	addPlan := func(rk analyticsRangeKey, authIdx string) {
		p := plans[rk]
		if p == nil {
			p = &queryPlan{key: rk, idxSet: map[string]struct{}{}}
			plans[rk] = p
		}
		if idx := strings.TrimSpace(authIdx); idx != "" {
			p.idxSet[idx] = struct{}{}
		} else {
			p.missingAuthIdx = true
		}
	}

	for _, t := range allTargets {
		addPlan(t.rangeKey, t.match.member.authIndex)
	}
	for _, t := range h24Targets {
		addPlan(t.rangeKey, t.match.member.authIndex)
	}

	var targets5h, targets7d []activeWindowCycleTarget
	for _, t := range cycleTargets {
		if t.kind == "5h" {
			targets5h = append(targets5h, t)
		} else if t.kind == "7d" {
			targets7d = append(targets7d, t)
		}
		addPlan(t.rangeKey, t.match.member.authIndex)
	}

	type queryOutcome struct {
		resp *cpampAnalyticsResp
		code int
		err  error
	}
	outcomes := make(map[analyticsRangeKey]queryOutcome, len(plans))
	var outcomesMu sync.Mutex
	var prices map[string]modelPriceEntry

	// Execute all deduplicated analytics queries + model-prices concurrently (bounded concurrency).
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		prices = c.getModelPrices(ctx, adminKey, now)
	}()

	for _, plan := range plans {
		var reqAuthIndices []string
		if !plan.missingAuthIdx && len(plan.idxSet) > 0 {
			reqAuthIndices = make([]string, 0, len(plan.idxSet))
			for idx := range plan.idxSet {
				reqAuthIndices = append(reqAuthIndices, idx)
			}
			sort.Strings(reqAuthIndices)
		}

		rk := plan.key
		wg.Add(1)
		go func(k analyticsRangeKey, idxs []string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			resp, code, err := c.fetchCPAMPAnalytics(ctx, adminKey, k.fromMs, k.toMs, idxs)
			outcomesMu.Lock()
			outcomes[k] = queryOutcome{resp: resp, code: code, err: err}
			outcomesMu.Unlock()
		}(rk, reqAuthIndices)
	}
	wg.Wait()

	checkMemberTargetsOK := func(tgts []memberRangeTarget) (bool, int) {
		for _, t := range tgts {
			o := outcomes[t.rangeKey]
			if o.err != nil || o.resp == nil {
				return false, o.code
			}
		}
		return true, http.StatusOK
	}
	checkCycleKindOK := func(tgts []activeWindowCycleTarget) (bool, int) {
		for _, t := range tgts {
			o := outcomes[t.rangeKey]
			if o.err != nil || o.resp == nil {
				return false, o.code
			}
		}
		return true, http.StatusOK
	}

	okAll, codeAll := checkMemberTargetsOK(allTargets)
	ok24h, code24h := checkMemberTargetsOK(h24Targets)
	ok5h, code5h := checkCycleKindOK(targets5h)
	ok7d, code7d := checkCycleKindOK(targets7d)

	anyFetched := (len(allTargets) > 0 && okAll) ||
		(len(h24Targets) > 0 && ok24h) ||
		(len(targets5h) > 0 && ok5h) ||
		(len(targets7d) > 0 && ok7d)
	if !anyFetched && (len(allTargets) > 0 || len(h24Targets) > 0 || len(targets5h) > 0 || len(targets7d) > 0) {
		log.Printf("[cpa] monitoring/analytics warning (all=%d, 24h=%d)", codeAll, code24h)
		if cached != nil && cached.accountsSig == accountsSig {
			applyCachedAccountCacheStats(accounts, cached.byAccountKey)
			return poolModelUsageResult{
				All:   cloneModelUsageSlice(cached.poolModelUsage),
				H24:   cloneModelUsageSlice(cached.poolModelUsage24),
				Win5h: cloneModelUsageSlice(cached.poolModelUsage5h),
				Win7d: cloneModelUsageSlice(cached.poolModelUsage7d),
			}
		}
		return poolModelUsageResult{}
	}

	nextByKey := make(map[string]cachedAccountCacheStats, len(accounts))
	var nextPoolModels, nextPoolModels24, nextPoolModels5h, nextPoolModels7d []AntigravityModelUsage
	sameAccountsCache := cached != nil && cached.accountsSig == accountsSig
	sameCycleCache := sameAccountsCache && cached.windowCyclesSig == windowCyclesSig
	if sameAccountsCache {
		nextPoolModels = cloneModelUsageSlice(cached.poolModelUsage)
		nextPoolModels24 = cloneModelUsageSlice(cached.poolModelUsage24)
		if sameCycleCache {
			nextPoolModels5h = cloneModelUsageSlice(cached.poolModelUsage5h)
			nextPoolModels7d = cloneModelUsageSlice(cached.poolModelUsage7d)
		}
		for k, v := range cached.byAccountKey {
			entry := cachedAccountCacheStats{
				InputTokens:       v.InputTokens,
				CachedTokens:      v.CachedTokens,
				CacheHitRate:      cloneFloatPtr(v.CacheHitRate),
				CacheSavedCost:    v.CacheSavedCost,
				InputTokens24h:    v.InputTokens24h,
				CachedTokens24h:   v.CachedTokens24h,
				CacheHitRate24h:   cloneFloatPtr(v.CacheHitRate24h),
				CacheSavedCost24h: v.CacheSavedCost24h,
				ModelUsage:        cloneModelUsageSlice(v.ModelUsage),
				ModelUsage24h:     cloneModelUsageSlice(v.ModelUsage24h),
			}
			if sameCycleCache {
				entry.ModelUsage5h = cloneModelUsageSlice(v.ModelUsage5h)
				entry.ModelUsage7d = cloneModelUsageSlice(v.ModelUsage7d)
			}
			nextByKey[k] = entry
		}
	}

	respByRange := make(map[analyticsRangeKey]*cpampAnalyticsResp, len(outcomes))
	for rk, o := range outcomes {
		if o.err == nil && o.resp != nil {
			respByRange[rk] = o.resp
		}
	}

	maxSeen := currentMaxLatestReqMs
	if okAll {
		allAggs, allPoolModels, allMaxSeen := aggregateMemberRangeCacheStats(allTargets, respByRange, prices)
		if allMaxSeen > maxSeen {
			maxSeen = allMaxSeen
		}
		nextPoolModels = finalizeModelUsageList(allPoolModels)
		for _, acc := range accounts {
			k := accountCacheKey(acc)
			st := nextByKey[k]
			inTok, cachedTok, rate, saved := finalizeCacheAgg(allAggs[k])
			st.InputTokens = inTok
			st.CachedTokens = cachedTok
			st.CacheHitRate = rate
			st.CacheSavedCost = saved
			st.ModelUsage = finalizeModelUsageList(allAggs[k].models)
			nextByKey[k] = st
		}
	} else {
		log.Printf("[cpa] monitoring/analytics all-time warning (status=%d)", codeAll)
	}

	if ok24h {
		w24Aggs, w24PoolModels, w24MaxSeen := aggregateMemberRangeCacheStats(h24Targets, respByRange, prices)
		if w24MaxSeen > maxSeen {
			maxSeen = w24MaxSeen
		}
		nextPoolModels24 = finalizeModelUsageList(w24PoolModels)
		for _, acc := range accounts {
			k := accountCacheKey(acc)
			st := nextByKey[k]
			inTok, cachedTok, rate, saved := finalizeCacheAgg(w24Aggs[k])
			st.InputTokens24h = inTok
			st.CachedTokens24h = cachedTok
			st.CacheHitRate24h = rate
			st.CacheSavedCost24h = saved
			st.ModelUsage24h = finalizeModelUsageList(w24Aggs[k].models)
			nextByKey[k] = st
		}
	} else {
		log.Printf("[cpa] monitoring/analytics 24h warning (status=%d)", code24h)
	}

	if ok5h {
		acc5h, pool5h, seen5h := aggregateWindowCycleModels(targets5h, respByRange, prices)
		if seen5h > maxSeen {
			maxSeen = seen5h
		}
		nextPoolModels5h = finalizeModelUsageList(pool5h)
		for _, acc := range accounts {
			k := accountCacheKey(acc)
			st := nextByKey[k]
			st.ModelUsage5h = finalizeModelUsageList(acc5h[k])
			nextByKey[k] = st
		}
	} else {
		log.Printf("[cpa] monitoring/analytics 5h cycle warning (status=%d)", code5h)
	}

	if ok7d {
		acc7d, pool7d, seen7d := aggregateWindowCycleModels(targets7d, respByRange, prices)
		if seen7d > maxSeen {
			maxSeen = seen7d
		}
		nextPoolModels7d = finalizeModelUsageList(pool7d)
		for _, acc := range accounts {
			k := accountCacheKey(acc)
			st := nextByKey[k]
			st.ModelUsage7d = finalizeModelUsageList(acc7d[k])
			nextByKey[k] = st
		}
	} else {
		log.Printf("[cpa] monitoring/analytics 7d cycle warning (status=%d)", code7d)
	}

	applyCachedAccountCacheStats(accounts, nextByKey)

	allQueriesOK := okAll && ok24h && ok5h && ok7d
	if allQueriesOK {
		c.analyticsCacheMu.Lock()
		c.analyticsCache = &cachedCPAMPAnalytics{
			accountsSig:      accountsSig,
			windowCyclesSig:  windowCyclesSig,
			maxLatestReqMs:   maxSeen,
			totalRequests:    currentTotalReq,
			fetchedAt:        now,
			byAccountKey:     nextByKey,
			poolModelUsage:   cloneModelUsageSlice(nextPoolModels),
			poolModelUsage24: cloneModelUsageSlice(nextPoolModels24),
			poolModelUsage5h: cloneModelUsageSlice(nextPoolModels5h),
			poolModelUsage7d: cloneModelUsageSlice(nextPoolModels7d),
		}
		c.analyticsCacheMu.Unlock()
	} else if cached == nil || cached.accountsSig != accountsSig || cached.windowCyclesSig != windowCyclesSig {
		// Partial fill on initial/account/cycle change: store what succeeded and retry after min refresh gap.
		c.analyticsCacheMu.Lock()
		c.analyticsCache = &cachedCPAMPAnalytics{
			accountsSig:      accountsSig,
			windowCyclesSig:  windowCyclesSig,
			maxLatestReqMs:   currentMaxLatestReqMs,
			totalRequests:    currentTotalReq,
			fetchedAt:        now.Add(-(analyticsIdleRefreshTTL - analyticsMinRefreshGap)),
			byAccountKey:     nextByKey,
			poolModelUsage:   cloneModelUsageSlice(nextPoolModels),
			poolModelUsage24: cloneModelUsageSlice(nextPoolModels24),
			poolModelUsage5h: cloneModelUsageSlice(nextPoolModels5h),
			poolModelUsage7d: cloneModelUsageSlice(nextPoolModels7d),
		}
		c.analyticsCacheMu.Unlock()
	}

	return poolModelUsageResult{
		All:   cloneModelUsageSlice(nextPoolModels),
		H24:   cloneModelUsageSlice(nextPoolModels24),
		Win5h: cloneModelUsageSlice(nextPoolModels5h),
		Win7d: cloneModelUsageSlice(nextPoolModels7d),
	}
}
