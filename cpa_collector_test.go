package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolveEffectiveResetTimeline(t *testing.T) {
	const dur5h int64 = 5 * 3600
	base := int64(1700000000)

	t.Run("multi-step forward lookahead confirms anchored reset", func(t *testing.T) {
		reset1 := base + 3600
		reset2 := reset1 + dur5h
		pts := []lampHistoryPoint{
			{T: reset1 - 30, R: 97.4, X: reset1},
			// Two rapid 100% samples right after reset before consumption starts
			{T: reset1 + 30, R: 100, X: reset2},
			{T: reset1 + 70, R: 100, X: reset2},
			{T: reset1 + 110, R: 99.8, X: reset2},
		}
		eff := resolveEffectiveResetTimeline(pts, reset1+600, dur5h)
		for i, want := range []int64{reset1, reset2, reset2, reset2} {
			if eff[i] != want {
				t.Fatalf("eff[%d] = %d, want %d", i, eff[i], want)
			}
		}
	})

	t.Run("unopened sliding window stays zero even with rapid polls", func(t *testing.T) {
		pts := []lampHistoryPoint{
			{T: base, R: 100, X: base + dur5h},
			{T: base + 20, R: 100, X: base + 20 + dur5h},
			{T: base + 900, R: 100, X: base + 900 + dur5h},
		}
		eff := resolveEffectiveResetTimeline(pts, base+1000, dur5h)
		for i, got := range eff {
			if got != 0 {
				t.Fatalf("eff[%d] = %d, want 0 for sliding unopened window", i, got)
			}
		}
	})

	t.Run("tail fresh-reset protection prevents 1-2m flicker", func(t *testing.T) {
		reset1 := base + 3600
		reset2 := reset1 + dur5h
		pts := []lampHistoryPoint{
			{T: reset1 - 30, R: 96.5, X: reset1},
			{T: reset1 + 30, R: 100, X: reset2},
			{T: reset1 + 65, R: 100, X: reset2},
		}
		eff := resolveEffectiveResetTimeline(pts, reset1+90, dur5h)
		if eff[1] != reset2 || eff[2] != reset2 {
			t.Fatalf("tail fresh reset not confirmed: eff=%v, want [%d %d %d]", eff, reset1, reset2, reset2)
		}
	})

	t.Run("single-point transient unopened glitch is smoothed", func(t *testing.T) {
		const dur7d int64 = 7 * 86400
		reset1 := base + 2*86400
		pts := []lampHistoryPoint{
			{T: base, R: 99.2, X: reset1},
			{T: base + 400, R: 100, X: base + 400 + dur7d}, // transient unopened glitch
			{T: base + 900, R: 99.2, X: reset1},
		}
		eff := resolveEffectiveResetTimeline(pts, base+1800, dur7d)
		for i, got := range eff {
			if got != reset1 {
				t.Fatalf("eff[%d] = %d, want %d (smoothed glitch)", i, got, reset1)
			}
		}
	})
}

func TestIsCycleReset(t *testing.T) {
	base := int64(1700000000)

	cases := []struct {
		name    string
		prev    lampHistoryPoint
		cur     lampHistoryPoint
		prevEff int64
		curEff  int64
		want    bool
	}{
		{
			name:    "condition A micro-consumption reset",
			prev:    lampHistoryPoint{T: base, R: 97.4, X: base + 30},
			cur:     lampHistoryPoint{T: base + 60, R: 100, X: base + 18030},
			prevEff: base + 30,
			curEff:  base + 18030,
			want:    true,
		},
		{
			name:    "condition A immediate burn delta r <= 0",
			prev:    lampHistoryPoint{T: base, R: 98.0, X: base + 30},
			cur:     lampHistoryPoint{T: base + 60, R: 96.5, X: base + 18030},
			prevEff: base + 30,
			curEff:  base + 18030,
			want:    true,
		},
		{
			name:    "condition B consumed cycle resets to unopened 100%",
			prev:    lampHistoryPoint{T: base, R: 99.2, X: base + 10000},
			cur:     lampHistoryPoint{T: base + 900, R: 100, X: base + 900 + 7*86400},
			prevEff: base + 10000,
			curEff:  0,
			want:    true,
		},
		{
			name:    "condition C missing x sharp jump fallback",
			prev:    lampHistoryPoint{T: base, R: 80.0, X: 0},
			cur:     lampHistoryPoint{T: base + 900, R: 100.0, X: 0},
			prevEff: 0,
			curEff:  0,
			want:    true,
		},
		{
			name:    "exclude first consumption opening unopened 100% window",
			prev:    lampHistoryPoint{T: base, R: 100, X: base + 7*86400},
			cur:     lampHistoryPoint{T: base + 900, R: 99.8, X: base + 900 + 7*86400 - 300},
			prevEff: 0,
			curEff:  base + 900 + 7*86400 - 300,
			want:    false,
		},
		{
			name:    "exclude full idle window releasing back to sliding window",
			prev:    lampHistoryPoint{T: base, R: 100, X: base + 600000},
			cur:     lampHistoryPoint{T: base + 900, R: 100, X: base + 900 + 7*86400},
			prevEff: base + 600000,
			curEff:  0,
			want:    false,
		},
		{
			name:    "same cycle small upward jitter is not a reset",
			prev:    lampHistoryPoint{T: base, R: 96.2, X: base + 10000},
			cur:     lampHistoryPoint{T: base + 900, R: 98.6, X: base + 10000},
			prevEff: base + 10000,
			curEff:  base + 10000,
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isCycleReset(tc.prev, tc.cur, tc.prevEff, tc.curEff)
			if got != tc.want {
				t.Fatalf("isCycleReset() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDownsamplePreservesMicroResetAndFiltersGlitch(t *testing.T) {
	const dur7d int64 = 7 * 86400
	const bucket4h int64 = 14400
	// Align base to a 4h bucket boundary
	base := int64(1700000000/bucket4h) * bucket4h

	resetA := base + 6*86400
	resetB := base + 3*3600 + 6*60 + dur7d // micro-reset inside bucket 0 (+3h06m)
	resetC := base + 4*3600 + 12*60 + dur7d

	tPreLow := base + 2*3600 + 30*60
	tPreReset := base + 3*3600
	tMicroReset := base + 3*3600 + 6*60 + 30 // 100% peak right after reset
	tPostBurn := base + 3*3600 + 45*60       // lower point in SAME 4h bucket
	tSecondReset := base + 4*3600 + 12*60    // early reset with slight consumption

	pts := []lampHistoryPoint{
		{T: base + 900, R: 99.2, X: resetA},
		{T: base + 1200, R: 100, X: base + 1200 + dur7d}, // single-point glitch (should be smoothed!)
		{T: base + 1800, R: 99.2, X: resetA},
		{T: tPreLow, R: 98.5, X: resetA},
		{T: tPreReset, R: 98.6, X: resetA},
		{T: tMicroReset, R: 100.0, X: resetB},
		{T: base + 3*3600 + 15*60, R: 98.7, X: resetB},
		{T: tPostBurn, R: 96.9, X: resetB},
		{T: base + 4*3600 + 1, R: 95.8, X: resetB},
		{T: tSecondReset, R: 99.99, X: resetC},
		{T: base + 5*3600, R: 94.9, X: resetC},
	}

	toSec := base + 6*3600
	eff := resolveEffectiveResetTimeline(pts, toSec, dur7d)
	sampled := downsampleHistoryPoints(pts, eff, base, toSec, bucket4h)
	cycleResets := extractCycleResets(sampled)
	resets := extractEffectiveResets(pts, eff, base, toSec, dur7d)

	// Verify 100% micro-reset peak and pre-reset low were both preserved in downsampled output
	foundPreLow, foundMicroPeak, foundSecond := false, false, false
	for _, p := range sampled {
		if p.T == tPreLow && p.R == 98.5 {
			foundPreLow = true
		}
		if p.T == tMicroReset && p.R == 100.0 {
			foundMicroPeak = true
		}
		if p.T == tSecondReset && p.R == 99.99 {
			foundSecond = true
		}
	}
	if !foundPreLow || !foundMicroPeak || !foundSecond {
		t.Fatalf("missing preserved points: preLow=%v microPeak=%v second=%v sampled=%+v", foundPreLow, foundMicroPeak, foundSecond, sampled)
	}

	// Verify exact cycle resets (glitch NOT included)
	if len(cycleResets) != 2 || cycleResets[0] != tMicroReset || cycleResets[1] != tSecondReset {
		t.Fatalf("cycleResets = %v, want [%d %d]", cycleResets, tMicroReset, tSecondReset)
	}

	// Verify resets transitions contain no glitch (only baseline resetA -> resetB -> resetC)
	if len(resets) != 3 || resets[0][1] != resetA || resets[1][1] != resetB || resets[2][1] != resetC {
		t.Fatalf("resets = %v, want 3 clean transitions [%d, %d, %d]", resets, resetA, resetB, resetC)
	}
}

func TestGetAccountHistoryEndToEnd(t *testing.T) {
	const dur5h int64 = 5 * 3600
	now := time.Now().Unix()
	reset3 := now - 45
	reset2 := reset3 - dur5h
	reset1 := reset2 - dur5h
	reset4 := reset3 + dur5h

	pts := []lampHistoryPoint{
		{T: reset1 - 60, R: 94.0, X: reset1},
		{T: reset1 + 30, R: 100.0, X: reset2},
		{T: reset1 + 900, R: 96.0, X: reset2},
		{T: reset2 - 30, R: 95.3, X: reset2}, // micro-burn < 5%
		{T: reset2 + 30, R: 100.0, X: reset3},
		{T: reset2 + 900, R: 98.2, X: reset3},
		{T: reset3 - 30, R: 97.4, X: reset3}, // micro-burn < 5%
		{T: reset3 + 30, R: 100.0, X: reset4},
	}

	c := NewCPACollector(CPAConfig{})
	c.histStore = &cpaHistoryStore{
		UpdatedAtSec: now,
		Accounts: map[string]*cpaAccountHistoryStore{
			"ag-ultra-1": {
				PublicID: "ag-ultra-1",
				Tier:     "Ultra",
				Windows: map[string]*cpaWindowHistory{
					"gemini_5h": {
						Key:             "gemini_5h",
						Group:           "gemini",
						Label:           "Gemini",
						WindowKind:      "5h",
						DurationSeconds: dur5h,
						Remaining:       100.0,
						ResetSec:        0, // simulate un-anchored effectiveResetSec right after fresh tail reset
						RawResetSec:     reset4,
						ObservedSec:     reset3 + 30,
						Points:          pts,
					},
				},
			},
		},
	}

	resp, ok := c.GetAccountHistory("ag-ultra-1", "5h", "24h")
	if !ok || resp == nil || len(resp.Series) != 1 {
		t.Fatalf("GetAccountHistory failed: ok=%v resp=%+v", ok, resp)
	}
	s := resp.Series[0]
	if len(s.CycleResets) != 3 {
		t.Fatalf("CycleResets = %v, want 3 entries", s.CycleResets)
	}
	if s.CycleResets[0] != reset1+30 || s.CycleResets[1] != reset2+30 || s.CycleResets[2] != reset3+30 {
		t.Fatalf("unexpected CycleResets = %v", s.CycleResets)
	}
	if s.ResetSec != reset4 {
		t.Fatalf("tail-protected ResetSec = %d, want %d", s.ResetSec, reset4)
	}
}

func TestBuildAccountWindowsPriorityRules(t *testing.T) {
	authIdx := "0123456789abcdef"
	base := time.Date(2026, 11, 24, 7, 30, 0, 0, time.UTC)
	resetAt := base.Add(3*time.Hour + 33*time.Minute + 16*time.Second)
	nowMs := base.Add(5 * time.Minute).UnixMilli()

	t.Run("never overwrites lamplighter float with fresher priority integer", func(t *testing.T) {
		lamp := &rawLamplighterState{
			Groups: map[string]rawLampGroup{
				"antigravity:" + authIdx + ":antigravity:gemini-models": {
					LastSeen: base.Unix(),
					Windows: map[string]rawLampWindow{
						"gemini-5h": {
							Remaining: 72.5111,
							Reset:     resetAt.Format(time.RFC3339),
							LastSeen:  base.Unix(),
						},
					},
				},
			},
		}
		prio := &rawPriorityState{
			Entries: map[string]rawPriorityEntry{
				authIdx + "|model_group=gemini": {
					ObservedAt:           base.Add(4 * time.Minute).Format(time.RFC3339Nano), // > 2m newer than lamplighter!
					ShortWindowRemaining: 73,                                                 // rounded integer!
					ShortWindowResetAt:   resetAt.Format(time.RFC3339),
				},
			},
		}

		wins := buildAccountWindows(authIdx, "Ultra", lamp, prio, nowMs)
		if len(wins) != 1 {
			t.Fatalf("got %d windows, want 1", len(wins))
		}
		w := wins[0]
		if math.Abs(w.remainingPercent-72.5111) > 1e-6 {
			t.Fatalf("remainingPercent = %v, want 72.5111 (must not overwrite with integer 73)", w.remainingPercent)
		}
		if w.observedAtMs != base.UnixMilli() {
			t.Fatalf("observedAtMs = %d, want %d", w.observedAtMs, base.UnixMilli())
		}
		if w.fromPriority {
			t.Fatalf("fromPriority = true, want false")
		}
	})

	t.Run("does not trigger false reset on unopened 100% sliding window", func(t *testing.T) {
		unopenedReset := base.Add(5 * time.Hour)
		lamp := &rawLamplighterState{
			Groups: map[string]rawLampGroup{
				"antigravity:" + authIdx + ":antigravity:claude-and-gpt-models": {
					LastSeen: base.Unix(),
					Windows: map[string]rawLampWindow{
						"3p-5h": {
							Remaining: 100.0,
							Reset:     unopenedReset.Format(time.RFC3339),
							LastSeen:  base.Unix(),
						},
					},
				},
			},
		}
		prio := &rawPriorityState{
			Entries: map[string]rawPriorityEntry{
				authIdx + "|model_group=claude_gpt": {
					ObservedAt:           base.Add(5 * time.Minute).Format(time.RFC3339Nano),
					ShortWindowRemaining: 100,
					ShortWindowResetAt:   unopenedReset.Add(5 * time.Minute).Format(time.RFC3339), // sliding!
				},
			},
		}
		wins := buildAccountWindows(authIdx, "Ultra", lamp, prio, nowMs)
		if len(wins) != 1 || wins[0].fromPriority {
			t.Fatalf("unopened sliding window should stay on lamplighter, got %+v", wins)
		}
	})

	t.Run("adopts priority when lamplighter lacks window", func(t *testing.T) {
		prio := &rawPriorityState{
			Entries: map[string]rawPriorityEntry{
				authIdx + "|model_group=gemini": {
					ObservedAt:           base.Add(2 * time.Minute).Format(time.RFC3339),
					ShortWindowRemaining: 88,
					ShortWindowResetAt:   resetAt.Format(time.RFC3339),
				},
			},
		}
		wins := buildAccountWindows(authIdx, "Ultra", nil, prio, nowMs)
		if len(wins) == 0 || wins[0].key != "gemini_5h" || wins[0].remainingPercent != 88 || !wins[0].fromPriority {
			t.Fatalf("expected priority fallback when lamplighter missing, got %+v", wins)
		}
	})

	t.Run("adopts priority on real new cycle reset", func(t *testing.T) {
		nextReset := resetAt.Add(5 * time.Hour)
		lamp := &rawLamplighterState{
			Groups: map[string]rawLampGroup{
				"antigravity:" + authIdx + ":antigravity:gemini-models": {
					LastSeen: base.Unix(),
					Windows: map[string]rawLampWindow{
						"gemini-5h": {
							Remaining: 42.345,
							Reset:     resetAt.Format(time.RFC3339),
							LastSeen:  base.Unix(),
						},
					},
				},
			},
		}
		prio := &rawPriorityState{
			Entries: map[string]rawPriorityEntry{
				authIdx + "|model_group=gemini": {
					ObservedAt:           resetAt.Add(30 * time.Second).Format(time.RFC3339),
					ShortWindowRemaining: 100,
					ShortWindowResetAt:   nextReset.Format(time.RFC3339),
				},
			},
		}
		wins := buildAccountWindows(authIdx, "Ultra", lamp, prio, resetAt.Add(45*time.Second).UnixMilli())
		if len(wins) != 1 {
			t.Fatalf("got %d windows, want 1", len(wins))
		}
		w := wins[0]
		if w.remainingPercent != 100 || w.resetAtMs != nextReset.UnixMilli() || !w.fromPriority || !w.priorityResetOrExhausted {
			t.Fatalf("expected priority real cycle reset adoption, got %+v", w)
		}
	})

	t.Run("adopts priority on exhaustion circuit-breaker", func(t *testing.T) {
		lamp := &rawLamplighterState{
			Groups: map[string]rawLampGroup{
				"antigravity:" + authIdx + ":antigravity:gemini-models": {
					LastSeen: base.Unix(),
					Windows: map[string]rawLampWindow{
						"gemini-5h": {
							Remaining: 4.567,
							Reset:     resetAt.Format(time.RFC3339),
							LastSeen:  base.Unix(),
						},
					},
				},
			},
		}
		prio := &rawPriorityState{
			Entries: map[string]rawPriorityEntry{
				authIdx + "|model_group=gemini": {
					ObservedAt:           base.Add(3 * time.Minute).Format(time.RFC3339),
					ShortWindowRemaining: 0,
					ShortWindowResetAt:   resetAt.Format(time.RFC3339),
				},
			},
		}
		wins := buildAccountWindows(authIdx, "Ultra", lamp, prio, nowMs)
		if len(wins) != 1 {
			t.Fatalf("got %d windows, want 1", len(wins))
		}
		w := wins[0]
		if w.remainingPercent != 0 || !w.fromPriority || !w.priorityResetOrExhausted {
			t.Fatalf("expected priority exhaustion adoption, got %+v", w)
		}
	})
}

func TestRefreshHistoryStoreNoIntegerPollutionAndEstimatedPoint(t *testing.T) {
	tmpDir := t.TempDir()
	histDir := filepath.Join(tmpDir, "history")
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		t.Fatal(err)
	}
	authIdx := "abcdef0123456789"
	now := time.Now().Truncate(time.Second)
	t1 := now.Add(-20 * time.Minute).Unix()
	t2 := now.Add(-5 * time.Minute).Unix()
	resetSec := now.Add(4 * time.Hour).Unix()

	jsonl := "" +
		`{"k":"s","t":` + strconvInt(t1) + `,"g":"antigravity:` + authIdx + `:antigravity:gemini-models","w":"gemini-5h","r":82.529,"x":` + strconvInt(resetSec) + `}` + "\n" +
		`{"k":"s","t":` + strconvInt(t2) + `,"g":"antigravity:` + authIdx + `:antigravity:gemini-models","w":"gemini-5h","r":72.511,"x":` + strconvInt(resetSec) + `}` + "\n"
	if err := os.WriteFile(filepath.Join(histDir, "2026-11-24.jsonl"), []byte(jsonl), 0o644); err != nil {
		t.Fatal(err)
	}

	c := NewCPACollector(CPAConfig{LamplighterDir: tmpDir})
	estRem := 69.123
	acc := &internalCPAAccount{
		authIndex: authIdx,
		publicID:  "ag-ultra-1",
		tier:      "Ultra",
		windows: []internalCPAWindow{
			{
				key:                       "gemini_5h",
				group:                     "gemini",
				label:                     "Gemini 5h",
				durationSeconds:           5 * 3600,
				remainingPercent:          73, // simulate non-reset integer priority point
				resetAtMs:                 resetSec * 1000,
				observedAtMs:              (t2 + 120) * 1000,
				fromPriority:              true,
				priorityResetOrExhausted:  false,
				hasPostSampleCheck:        true,
				postSampleRequests:        12,
				postSampleCostUSD:         16.2,
				estimatedRemainingPercent: &estRem,
			},
		},
	}

	c.refreshHistoryStore([]*internalCPAAccount{acc}, now)
	resp, ok := c.GetAccountHistory("ag-ultra-1", "5h", "24h")
	if !ok || len(resp.Series) != 1 {
		t.Fatalf("GetAccountHistory failed: ok=%v resp=%+v", ok, resp)
	}
	s := resp.Series[0]
	// Points MUST remain strictly the 2 real .jsonl float points (no integer 73 appended, no estimated_point mixed in!)
	if len(s.Points) != 2 {
		t.Fatalf("len(Points) = %d, want 2 (must not append non-reset integer or estimated point): %v", len(s.Points), s.Points)
	}
	if s.Points[1][1] != 72.511 {
		t.Fatalf("last point remaining = %v, want 72.511", s.Points[1][1])
	}
	if len(s.EstimatedPoint) != 2 || s.EstimatedPoint[1] != 69.123 {
		t.Fatalf("EstimatedPoint = %v, want [%d, 69.123]", s.EstimatedPoint, now.Unix())
	}
	if s.PostSampleRequests == nil || *s.PostSampleRequests != 12 {
		t.Fatalf("PostSampleRequests = %v, want 12", s.PostSampleRequests)
	}
}

func strconvInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestApplyWindowUsageForecastAndPostSampleEstimate(t *testing.T) {
	winStart := int64(1700000000000)
	obsMs := winStart + 90*60*1000
	curTo := obsMs + 10*60*1000

	t.Run("normal active window computes quota forecast and post-sample estimated remaining", func(t *testing.T) {
		w := &internalCPAWindow{
			key:              "gemini_5h",
			durationSeconds:  5 * 3600,
			remainingPercent: 72.511,
			resetAtMs:        winStart + 5*3600*1000,
			observedAtMs:     obsMs,
		}
		cur := &cpampWindowUsageItem{Matched: true, TotalRequests: 925, TotalTokens: 315_000_000, TotalCost: 136.67}
		fb := &cpampWindowUsageItem{Matched: true, TotalRequests: 915, TotalTokens: 312_000_000, TotalCost: 131.97}
		prev := &cpampWindowUsageItem{Matched: true, TotalRequests: 2500, TotalTokens: 1_000_000_000, TotalCost: 470.00}

		applyWindowUsageForecast(w, cur, fb, prev, winStart, curTo)

		if !w.hasForecast || w.forecastBasis != "quota" {
			t.Fatalf("forecast = (%v, %s), want (true, quota)", w.hasForecast, w.forecastBasis)
		}
		wantForecastCost := round2(131.97 * (100.0 / (100.0 - 72.511)))
		if math.Abs(w.forecastCost-wantForecastCost) > 0.02 {
			t.Fatalf("forecastCost = %v, want %v", w.forecastCost, wantForecastCost)
		}
		if math.Abs(w.postSampleCostUSD-4.70) > 1e-6 || w.postSampleTokens != 3_000_000 || w.postSampleRequests != 10 {
			t.Fatalf("postSample = (cost=%v, tok=%d, req=%d), want (4.70, 3000000, 10)", w.postSampleCostUSD, w.postSampleTokens, w.postSampleRequests)
		}
		if w.estimatedRemainingPercent == nil {
			t.Fatalf("estimatedRemainingPercent is nil")
		}
		wantEst := round3(72.511 - (4.70/w.forecastCost)*100.0)
		if math.Abs(*w.estimatedRemainingPercent-wantEst) > 0.002 {
			t.Fatalf("estimatedRemainingPercent = %v, want %v", *w.estimatedRemainingPercent, wantEst)
		}
	})

	t.Run("tiny usedPct (< 0.5%) avoids noisy clamp and falls back to previous", func(t *testing.T) {
		w := &internalCPAWindow{
			key:              "gemini_5h",
			durationSeconds:  5 * 3600,
			remainingPercent: 99.8, // usedPct = 0.2% < 0.5%
			resetAtMs:        winStart + 5*3600*1000,
			observedAtMs:     obsMs,
		}
		cur := &cpampWindowUsageItem{Matched: true, TotalRequests: 300, TotalTokens: 150_000_000, TotalCost: 80.00}
		fb := &cpampWindowUsageItem{Matched: true, TotalRequests: 2, TotalTokens: 1_000_000, TotalCost: 0.50}
		prev := &cpampWindowUsageItem{Matched: true, TotalRequests: 2000, TotalTokens: 1_000_000_000, TotalCost: 480.00}

		applyWindowUsageForecast(w, cur, fb, prev, winStart, curTo)

		if !w.hasForecast || w.forecastBasis != "previous" || w.forecastCost != 480.00 {
			t.Fatalf("expected previous fallback $480, got has=%v basis=%s cost=%v", w.hasForecast, w.forecastBasis, w.forecastCost)
		}
		if w.estimatedRemainingPercent == nil {
			t.Fatalf("expected estimatedRemainingPercent from previous fullCost")
		}
		wantEst := round3(99.8 - (79.50/480.00)*100.0)
		if math.Abs(*w.estimatedRemainingPercent-wantEst) > 0.01 {
			t.Fatalf("estimatedRemainingPercent = %v, want %v", *w.estimatedRemainingPercent, wantEst)
		}
	})

	t.Run("post-sample burst exceeding raw estimate while remaining > 1.5% never clamps to current", func(t *testing.T) {
		w := &internalCPAWindow{
			key:              "gemini_5h",
			durationSeconds:  5 * 3600,
			remainingPercent: 99.0, // usedPct = 1.0% >= 0.5%
			resetAtMs:        winStart + 5*3600*1000,
			observedAtMs:     obsMs,
		}
		cur := &cpampWindowUsageItem{Matched: true, TotalRequests: 300, TotalTokens: 150_000_000, TotalCost: 80.00}
		fb := &cpampWindowUsageItem{Matched: true, TotalRequests: 2, TotalTokens: 1_000_000, TotalCost: 0.50} // rawEst = $50 < $80

		// Without previous: must NOT fabricate contradictory "$80 used / $80 full"
		applyWindowUsageForecast(w, cur, fb, nil, winStart, curTo)
		if w.hasForecast {
			t.Fatalf("expected no self-contradictory forecast when cur > est and rem > 1.5%% without prev, got basis=%s cost=%v", w.forecastBasis, w.forecastCost)
		}
	})

	t.Run("near exhaustion (<= 1.5%) allows lower-bound clamp", func(t *testing.T) {
		w := &internalCPAWindow{
			key:              "gemini_5h",
			durationSeconds:  5 * 3600,
			remainingPercent: 1.0,
			resetAtMs:        winStart + 5*3600*1000,
			observedAtMs:     obsMs,
		}
		cur := &cpampWindowUsageItem{Matched: true, TotalRequests: 2010, TotalTokens: 1_005_000_000, TotalCost: 485.00}
		fb := &cpampWindowUsageItem{Matched: true, TotalRequests: 2000, TotalTokens: 990_000_000, TotalCost: 475.00} // rawEst = 479.80 < 485

		applyWindowUsageForecast(w, cur, fb, nil, winStart, curTo)
		if !w.hasForecast || w.forecastBasis != "quota" || w.forecastCost != 485.00 || w.forecastTokens != 1_005_000_000 {
			t.Fatalf("expected near-exhaustion clamp to cur, got has=%v basis=%s cost=%v tok=%d", w.hasForecast, w.forecastBasis, w.forecastCost, w.forecastTokens)
		}
	})
}

func TestForecastBaseMemoryCache(t *testing.T) {
	var fbRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req cpampWindowUsageReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad req", 400)
			return
		}
		items := make([]cpampWindowUsageItem, 0, len(req.Windows))
		for _, tgt := range req.Windows {
			if filepath.Ext(tgt.RequestKey) == "" && len(tgt.RequestKey) > 0 {
				// Identify forecast_base targets
				if len(tgt.RequestKey) >= 13 && tgt.RequestKey[len(tgt.RequestKey)-13:] == "forecast_base" {
					fbRequests.Add(1)
					items = append(items, cpampWindowUsageItem{
						RequestKey:    tgt.RequestKey,
						Matched:       true,
						TotalRequests: 500,
						TotalTokens:   200_000_000,
						TotalCost:     100.0,
					})
					continue
				}
			}
			items = append(items, cpampWindowUsageItem{
				RequestKey:    tgt.RequestKey,
				Matched:       true,
				TotalRequests: 520,
				TotalTokens:   208_000_000,
				TotalCost:     104.0,
			})
		}
		_ = json.NewEncoder(w).Encode(cpampWindowUsageResp{Items: items})
	}))
	defer srv.Close()

	c := NewCPACollector(CPAConfig{CPAMPBaseURL: srv.URL})
	nowMs := time.Now().UnixMilli()
	resetMs := nowMs + 3*3600*1000
	obsMs := nowMs - 5*60*1000

	makeAcc := func() []*internalCPAAccount {
		return []*internalCPAAccount{
			{
				rowKey:    "ag-row-0",
				authIndex: "idx1",
				publicID:  "ag-ultra-1",
				windows: []internalCPAWindow{
					{
						key:              "gemini_5h",
						providerWindowID: "gemini-5h",
						modelScopeKey:    "gemini",
						durationSeconds:  5 * 3600,
						remainingPercent: 75.0,
						resetAtMs:        resetMs,
						observedAtMs:     obsMs,
					},
				},
			},
		}
	}

	// First call: queries forecast_base from CPAMP and caches it
	accs1 := makeAcc()
	if _, err := c.enrichWindowUsage(context.Background(), "test-key", accs1, nowMs); err != nil {
		t.Fatalf("first enrichWindowUsage failed: %v", err)
	}
	if fbRequests.Load() != 1 {
		t.Fatalf("fbRequests after 1st call = %d, want 1", fbRequests.Load())
	}
	if accs1[0].windows[0].forecastCost != 400.0 || accs1[0].windows[0].postSampleCostUSD != 4.0 {
		t.Fatalf("unexpected 1st forecast/postSample: %+v", accs1[0].windows[0])
	}

	// Second call 15s later with same (account, window, winStart, obs): MUST hit memory cache (0 new forecast_base calls)
	accs2 := makeAcc()
	if _, err := c.enrichWindowUsage(context.Background(), "test-key", accs2, nowMs+15_000); err != nil {
		t.Fatalf("second enrichWindowUsage failed: %v", err)
	}
	if fbRequests.Load() != 1 {
		t.Fatalf("fbRequests after 2nd call = %d, want 1 (should hit cache)", fbRequests.Load())
	}
	if accs2[0].windows[0].forecastCost != 400.0 || accs2[0].windows[0].postSampleCostUSD != 4.0 {
		t.Fatalf("unexpected 2nd cached forecast/postSample: %+v", accs2[0].windows[0])
	}
}

func TestRefreshCoordinatorDebounceSingleflightAndRerun(t *testing.T) {
	var fakeNowMu sync.Mutex
	fakeNow := time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		fakeNowMu.Lock()
		defer fakeNowMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		fakeNowMu.Lock()
		fakeNow = fakeNow.Add(d)
		fakeNowMu.Unlock()
	}

	var runs atomic.Int32
	blockCh := make(chan struct{})
	startedCh := make(chan struct{}, 4)

	rc := NewRefreshCoordinator(4*time.Second, func(ctx context.Context) {
		n := runs.Add(1)
		startedCh <- struct{}{}
		if n == 2 {
			<-blockCh
		}
	})
	rc.nowFn = getNow

	ctx := context.Background()

	// 1. Initial blocking run
	rc.RunBlocking(ctx)
	<-startedCh
	if runs.Load() != 1 {
		t.Fatalf("runs = %d, want 1", runs.Load())
	}

	// 2. ?fresh=1 within < 4s must be debounced
	advance(2 * time.Second)
	if refreshed := rc.RefreshIfStale(ctx, ctx); refreshed {
		t.Fatalf("expected RefreshIfStale within 2s to debounce (return false)")
	}
	if runs.Load() != 1 {
		t.Fatalf("runs after debounce = %d, want 1", runs.Load())
	}

	// 3. ?fresh=1 after >= 4s triggers run #2; concurrent caller coalesces via singleflight;
	//    a mid-flight file-change trigger queues run #3!
	advance(3 * time.Second) // total 5s >= 4s
	var wg sync.WaitGroup
	wg.Add(2)
	var r1, r2 bool
	go func() {
		defer wg.Done()
		r1 = rc.RefreshIfStale(ctx, ctx)
	}()
	<-startedCh // run #2 is now in flight
	go func() {
		defer wg.Done()
		r2 = rc.RefreshIfStale(ctx, ctx)
	}()
	// Give second caller a moment to attach to doneCh, then fire mid-flight lamplighter rerun trigger
	time.Sleep(25 * time.Millisecond)
	rc.TriggerBackground(ctx, true)
	close(blockCh)
	wg.Wait()

	if !r1 || !r2 {
		t.Fatalf("expected both coalesced fresh callers to return true, got r1=%v r2=%v", r1, r2)
	}
	// Wait for queued rerun #3
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for queued mid-flight rerun")
	}
	if runs.Load() != 3 {
		t.Fatalf("runs = %d, want 3 (1 initial + 1 coalesced fresh + 1 queued file-change rerun)", runs.Load())
	}
}

func TestCheckLamplighterStateChanged(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	if err := os.WriteFile(stateFile, []byte(`{"groups":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	c := NewCPACollector(CPAConfig{LamplighterDir: dir})
	// Prime
	if !c.CheckLamplighterStateChanged() {
		t.Fatalf("expected first stat check to report initial presence")
	}
	if c.CheckLamplighterStateChanged() {
		t.Fatalf("expected unchanged file to return false")
	}
	// Write updated state with different size
	if err := os.WriteFile(stateFile, []byte(`{"groups":{"a":{}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !c.CheckLamplighterStateChanged() {
		t.Fatalf("expected modified file to return true")
	}
	if c.CheckLamplighterStateChanged() {
		t.Fatalf("expected steady file after modification to return false")
	}
}

func TestCacheAnalyticsCalculationAndEdgeCases(t *testing.T) {
	authA := "aaaa1111bbbb2222" // normal: cached_tokens=0 + cache_read_tokens > 0
	authB := "cccc3333dddd4444" // extreme 499 abort: cache_read_tokens > input_tokens (must clamp to 100%)
	authC := "eeee5555ffff6666" // empty account: input_tokens == 0 -> CacheHitRate must be nil
	authD := "1111222233334444" // input > 0, cached == 0 -> CacheHitRate must be 0.0

	var priceCalls atomic.Int32
	var analyticsCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/management/model-prices":
			priceCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"prices": map[string]any{
					"gemini-4-neon": map[string]any{
						"prompt": 3.0, "cacheRead": 0.15, "cache": 0.15,
						"promptConfigured": true, "cacheReadConfigured": true,
					},
					"gemini-4-carbon": map[string]any{
						"prompt": 2.0, "cacheRead": 0.1, "cache": 0.1,
						"promptConfigured": true, "cacheReadConfigured": true,
					},
					// Unconfigured cacheRead (like image models) -> must not count savings
					"gemini-3.1-flash-image": map[string]any{
						"prompt": 0.5, "cache": 0, "promptConfigured": true,
					},
					// prompt <= cacheRead -> must yield 0 savings
					"weird-negative-spread": map[string]any{
						"prompt": 0.5, "cacheRead": 0.8,
					},
				},
			})
		case "/v0/management/monitoring/analytics":
			analyticsCalls.Add(1)
			var req cpampAnalyticsReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			if req.FromMs < 1 {
				http.Error(w, "from_ms must be >= 1", http.StatusBadRequest)
				return
			}
			if !req.Include.AccountStats {
				http.Error(w, "include.account_stats required", http.StatusBadRequest)
				return
			}
			if req.FromMs == 1 {
				// All-time payload
				_ = json.NewEncoder(w).Encode(map[string]any{
					"generated_at_ms": req.ToMs,
					"account_stats": []map[string]any{
						{
							"auth_indices":      []string{authA},
							"input_tokens":      10_000_000,
							"cached_tokens":     0,
							"cache_read_tokens": 9_000_000,
							"last_seen_ms":      req.ToMs - 5000,
							"models": []map[string]any{
								{
									"model":             "gemini-4-neon",
									"input_tokens":      6_000_000,
									"cached_tokens":     0,
									"cache_read_tokens": 5_000_000, // 5M * (3.0 - 0.15) / 1M = $14.25
									"cache_hit_tokens":  5_000_000,
								},
								{
									"model":             "gemini-4-carbon",
									"input_tokens":      3_000_000,
									"cached_tokens":     0,
									"cache_read_tokens": 3_000_000, // 3M * (2.0 - 0.10) / 1M = $5.70
									"cache_hit_tokens":  3_000_000,
								},
								{
									"model":             "gemini-3.1-flash-image",
									"input_tokens":      400_000,
									"cached_tokens":     0,
									"cache_read_tokens": 400_000, // unconfigured cacheRead -> $0
								},
								{
									"model":             "weird-negative-spread",
									"input_tokens":      300_000,
									"cached_tokens":     0,
									"cache_read_tokens": 300_000, // prompt <= cacheRead -> $0
								},
								{
									"model":             "unknown-unpriced-model",
									"input_tokens":      300_000,
									"cached_tokens":     0,
									"cache_read_tokens": 300_000, // missing price -> $0
								},
							},
						},
						{
							// 499 abort overflow: cache_read_tokens > input_tokens -> must clamp!
							"auth_indices":      []string{authB},
							"input_tokens":      1_000_000,
							"cached_tokens":     100_000,
							"cache_read_tokens": 1_200_000,
							"last_seen_ms":      req.ToMs - 10000,
							"models": []map[string]any{
								{
									"model":             "gemini-4-neon",
									"input_tokens":      1_000_000,
									"cached_tokens":     100_000,
									"cache_read_tokens": 1_200_000, // clamped to 1M -> $2.85
								},
							},
						},
						{
							// Empty account: input == 0
							"auth_indices":      []string{authC},
							"input_tokens":      0,
							"cached_tokens":     0,
							"cache_read_tokens": 0,
						},
						{
							// Zero cache hits with positive input -> 0% (non-nil)
							"auth_indices":      []string{authD},
							"input_tokens":      500_000,
							"cached_tokens":     0,
							"cache_read_tokens": 0,
						},
					},
				})
				return
			}
			// 24h payload
			_ = json.NewEncoder(w).Encode(map[string]any{
				"generated_at_ms": req.ToMs,
				"account_stats": []map[string]any{
					{
						"auth_indices":      []string{authA},
						"input_tokens":      2_000_000,
						"cached_tokens":     0,
						"cache_read_tokens": 1_864_000, // 93.2%
						"last_seen_ms":      req.ToMs - 5000,
						"models": []map[string]any{
							{
								"model":             "gemini-4-neon",
								"input_tokens":      2_000_000,
								"cached_tokens":     0,
								"cache_read_tokens": 1_864_000, // 1.864M * 2.85 / 1M = $5.3124 -> $5.31
							},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	baseNow := time.Date(2026, 11, 26, 12, 7, 30, 0, time.UTC)
	c := NewCPACollector(CPAConfig{CPAMPBaseURL: srv.URL})
	c.nowFn = func() time.Time { return baseNow }

	accounts := []*internalCPAAccount{
		{publicID: "ag-ultra-1", authIndex: authA, history: AntigravityAccountHistory{Available: true, TotalRequests: 100, LatestRequestAtMs: baseNow.UnixMilli() - 5000}},
		{publicID: "ag-pro-1", authIndex: authB, history: AntigravityAccountHistory{Available: true, TotalRequests: 20, LatestRequestAtMs: baseNow.UnixMilli() - 10000}},
		{publicID: "ag-pro-2", authIndex: authC, history: AntigravityAccountHistory{Available: true, TotalRequests: 0}},
		{publicID: "ag-free-1", authIndex: authD, history: AntigravityAccountHistory{Available: true, TotalRequests: 5}},
	}

	c.enrichCacheAnalytics(context.Background(), "dummy-key", accounts, baseNow)

	if priceCalls.Load() != 1 || analyticsCalls.Load() != 2 {
		t.Fatalf("calls = (price=%d, analytics=%d), want (1, 2)", priceCalls.Load(), analyticsCalls.Load())
	}

	// Account A: 9M / 10M = 90%, saved = 14.25 + 5.70 = 19.95; 24h: 93.2%, saved = 5.31
	hA := accounts[0].history
	if hA.InputTokens != 10_000_000 || hA.CachedTokens != 9_000_000 {
		t.Fatalf("accA tokens = (%d, %d), want (10M, 9M)", hA.InputTokens, hA.CachedTokens)
	}
	if hA.CacheHitRate == nil || *hA.CacheHitRate != 90.0 {
		t.Fatalf("accA CacheHitRate = %v, want 90.0", hA.CacheHitRate)
	}
	if math.Abs(hA.CacheSavedCost-19.95) > 1e-6 {
		t.Fatalf("accA CacheSavedCost = %v, want 19.95", hA.CacheSavedCost)
	}
	if hA.InputTokens24h != 2_000_000 || hA.CachedTokens24h != 1_864_000 {
		t.Fatalf("accA 24h tokens = (%d, %d), want (2M, 1.864M)", hA.InputTokens24h, hA.CachedTokens24h)
	}
	if hA.CacheHitRate24h == nil || *hA.CacheHitRate24h != 93.2 {
		t.Fatalf("accA CacheHitRate24h = %v, want 93.2", hA.CacheHitRate24h)
	}
	if math.Abs(hA.CacheSavedCost24h-5.31) > 1e-6 {
		t.Fatalf("accA CacheSavedCost24h = %v, want 5.31", hA.CacheSavedCost24h)
	}

	// Account B: clamped to 1M / 1M = 100%, saved = $2.85
	hB := accounts[1].history
	if hB.InputTokens != 1_000_000 || hB.CachedTokens != 1_000_000 {
		t.Fatalf("accB clamped tokens = (%d, %d), want (1M, 1M)", hB.InputTokens, hB.CachedTokens)
	}
	if hB.CacheHitRate == nil || *hB.CacheHitRate != 100.0 {
		t.Fatalf("accB CacheHitRate = %v, want 100.0", hB.CacheHitRate)
	}
	if math.Abs(hB.CacheSavedCost-2.85) > 1e-6 {
		t.Fatalf("accB CacheSavedCost = %v, want 2.85", hB.CacheSavedCost)
	}

	// Account C: empty -> nil rate, 0 tokens, 0 cost
	hC := accounts[2].history
	if hC.InputTokens != 0 || hC.CachedTokens != 0 || hC.CacheHitRate != nil || hC.CacheSavedCost != 0 {
		t.Fatalf("accC expected empty cache stats, got %+v", hC)
	}

	// Account D: 0 / 500k -> non-nil 0.0%
	hD := accounts[3].history
	if hD.InputTokens != 500_000 || hD.CachedTokens != 0 || hD.CacheHitRate == nil || *hD.CacheHitRate != 0 {
		t.Fatalf("accD expected 0%% cache hit rate, got %+v", hD)
	}
}

func TestAnalyticsCacheETagStabilityThrottleAndFallback(t *testing.T) {
	tmpAuths := t.TempDir()
	authFile := "ag-test-1.json"
	if err := os.WriteFile(filepath.Join(tmpAuths, authFile), []byte(`{"type":"antigravity","disabled":false,"email":"demo@example.invalid"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	authIdx := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", authFile)

	var mu sync.Mutex
	latestReqMs := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC).UnixMilli()
	totalReqs := int64(1000)
	cachedAll := int64(8_980_000)
	cached24h := int64(932_000)
	failAnalytics := false
	failPrices := false

	var analyticsCalls atomic.Int32
	var priceCalls atomic.Int32
	var last24hReq cpampAnalyticsReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		curLatest := latestReqMs
		curTotalReqs := totalReqs
		curCachedAll := cachedAll
		curCached24h := cached24h
		shouldFailAnalytics := failAnalytics
		shouldFailPrices := failPrices
		mu.Unlock()

		switch r.URL.Path {
		case "/v0/management/auth-files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{
						"name":       authFile,
						"provider":   "antigravity",
						"auth_index": authIdx,
						"disabled":   false,
					},
				},
			})
		case "/v0/management/monitoring/account-history":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"row_key":        "ag-row-0",
						"matched":        true,
						"total_requests": curTotalReqs,
						"success_calls":  curTotalReqs - 10,
						"failure_calls":  10,
						"total_tokens":   12_000_000,
						"total_cost":     120.0,
						"latest_request": map[string]any{"timestamp_ms": curLatest, "ok": true, "status_code": 200},
					},
				},
			})
		case "/v0/management/monitoring/account-window-usage":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		case "/v0/management/model-prices":
			priceCalls.Add(1)
			if shouldFailPrices {
				http.Error(w, "prices down", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"prices": map[string]any{
					"gemini-4-neon": map[string]any{"prompt": 3.0, "cacheRead": 0.15},
				},
			})
		case "/v0/management/monitoring/analytics":
			analyticsCalls.Add(1)
			if shouldFailAnalytics {
				http.Error(w, "analytics error", http.StatusInternalServerError)
				return
			}
			var req cpampAnalyticsReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad req", http.StatusBadRequest)
				return
			}
			if req.FromMs == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"generated_at_ms": req.ToMs,
					"account_stats": []map[string]any{
						{
							"auth_indices":      []string{authIdx},
							"input_tokens":      10_000_000,
							"cached_tokens":     0,
							"cache_read_tokens": curCachedAll,
							"last_seen_ms":      curLatest,
							"models": []map[string]any{
								{"model": "gemini-4-neon", "input_tokens": 10_000_000, "cache_read_tokens": curCachedAll},
							},
						},
					},
				})
				return
			}
			mu.Lock()
			last24hReq = req
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"generated_at_ms": req.ToMs,
				"account_stats": []map[string]any{
					{
						"auth_indices":      []string{authIdx},
						"input_tokens":      1_000_000,
						"cached_tokens":     0,
						"cache_read_tokens": curCached24h,
						"last_seen_ms":      curLatest,
						"models": []map[string]any{
							{"model": "gemini-4-neon", "input_tokens": 1_000_000, "cache_read_tokens": curCached24h},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fakeNow := time.Date(2026, 11, 26, 12, 1, 15, 0, time.UTC)
	c := NewCPACollector(CPAConfig{
		AuthsDir:         tmpAuths,
		ContainerAuthDir: "/root/.cli-proxy-api",
		CPAMPBaseURL:     srv.URL,
		AdminKeyEnv:      "test-admin-key",
	})
	c.nowFn = func() time.Time { return fakeNow }

	state := &BoardState{}
	collectAndSet := func() Snapshot {
		ag := c.Collect(context.Background())
		snap := Snapshot{
			GeneratedAtMs:          fakeNow.UnixMilli(),
			RefreshIntervalSeconds: 15,
			Antigravity:            ag,
		}
		state.Set(snap)
		return snap
	}

	// 1. Initial collect populates cache & pool summary
	snap1 := collectAndSet()
	if snap1.Antigravity.Status != "online" || len(snap1.Antigravity.Accounts) != 1 {
		t.Fatalf("unexpected initial pool: %+v", snap1.Antigravity)
	}
	if analyticsCalls.Load() != 2 || priceCalls.Load() != 1 {
		t.Fatalf("initial calls = (analytics=%d, prices=%d), want (2, 1)", analyticsCalls.Load(), priceCalls.Load())
	}
	if snap1.Antigravity.Summary.WeightedCacheHitRate == nil || *snap1.Antigravity.Summary.WeightedCacheHitRate != 89.8 {
		t.Fatalf("initial WeightedCacheHitRate = %v, want 89.8", snap1.Antigravity.Summary.WeightedCacheHitRate)
	}
	if snap1.Antigravity.Summary.WeightedCacheHitRate24h == nil || *snap1.Antigravity.Summary.WeightedCacheHitRate24h != 93.2 {
		t.Fatalf("initial WeightedCacheHitRate24h = %v, want 93.2", snap1.Antigravity.Summary.WeightedCacheHitRate24h)
	}
	if math.Abs(snap1.Antigravity.Summary.TotalCacheSavedCost-25.59) > 1e-6 {
		t.Fatalf("initial TotalCacheSavedCost = %v, want 25.59", snap1.Antigravity.Summary.TotalCacheSavedCost)
	}
	v1, _ := state.GetView(snapshotViewFull)

	// 2. Idle poll 15s later (no new requests): 0 new analytics calls, semantic ETag MUST stay identical!
	fakeNow = fakeNow.Add(15 * time.Second)
	collectAndSet()
	if analyticsCalls.Load() != 2 || priceCalls.Load() != 1 {
		t.Fatalf("idle poll should hit cache: calls = (analytics=%d, prices=%d), want (2, 1)", analyticsCalls.Load(), priceCalls.Load())
	}
	v2, _ := state.GetView(snapshotViewFull)
	if v2.etag != v1.etag {
		t.Fatalf("idle semantic ETag changed: %q != %q", v2.etag, v1.etag)
	}

	// 3. New request arrives only 5s after last refresh -> throttled by 15s min gap?
	//    Actually fakeNow is currently +15s from initial fetch, so trigger one refresh first, then test 5s throttle!
	mu.Lock()
	latestReqMs = fakeNow.UnixMilli()
	totalReqs = 1001
	cachedAll = 9_100_000 // 91.0%
	cached24h = 945_000   // 94.5%
	mu.Unlock()

	snap3 := collectAndSet()
	if analyticsCalls.Load() != 4 || priceCalls.Load() != 1 {
		t.Fatalf("new traffic >=15s should refresh analytics (keep 10m price cache): calls=(%d,%d), want (4,1)", analyticsCalls.Load(), priceCalls.Load())
	}
	if *snap3.Antigravity.Summary.WeightedCacheHitRate != 91.0 || *snap3.Antigravity.Summary.WeightedCacheHitRate24h != 94.5 {
		t.Fatalf("updated hit rates = (%v, %v), want (91.0, 94.5)", *snap3.Antigravity.Summary.WeightedCacheHitRate, *snap3.Antigravity.Summary.WeightedCacheHitRate24h)
	}
	v3, _ := state.GetView(snapshotViewFull)
	if v3.etag == v1.etag {
		t.Fatalf("ETag must change when cache stats update")
	}

	// 4. Burst request 5s later (< 15s throttle): must be throttled, no extra analytics call
	fakeNow = fakeNow.Add(5 * time.Second)
	mu.Lock()
	latestReqMs = fakeNow.UnixMilli()
	totalReqs = 1002
	cachedAll = 9_200_000
	mu.Unlock()
	collectAndSet()
	if analyticsCalls.Load() != 4 {
		t.Fatalf("burst within 5s must be throttled: analyticsCalls=%d, want 4", analyticsCalls.Load())
	}

	// 5. 10s later (total 15s since last analytics refresh): catches up automatically!
	fakeNow = fakeNow.Add(10 * time.Second)
	snap5 := collectAndSet()
	if analyticsCalls.Load() != 6 {
		t.Fatalf("post-throttle catch-up failed: analyticsCalls=%d, want 6", analyticsCalls.Load())
	}
	if *snap5.Antigravity.Summary.WeightedCacheHitRate != 92.0 {
		t.Fatalf("caught-up rate = %v, want 92.0", *snap5.Antigravity.Summary.WeightedCacheHitRate)
	}

	// 6. Idle for 5 minutes: triggers idle refresh with 5m-aligned 24h bounds!
	fakeNow = fakeNow.Add(5*time.Minute + 12*time.Second)
	collectAndSet()
	if analyticsCalls.Load() != 8 {
		t.Fatalf("5m idle TTL refresh did not trigger: analyticsCalls=%d, want 8", analyticsCalls.Load())
	}
	mu.Lock()
	idle24h := last24hReq
	mu.Unlock()
	if idle24h.ToMs%analyticsWindowAlignMs != 0 || idle24h.FromMs != idle24h.ToMs-24*3600*1000 {
		t.Fatalf("idle 24h query not 5m-aligned: from=%d to=%d", idle24h.FromMs, idle24h.ToMs)
	}

	// 7. Analytics & model-prices errors on next refresh: gracefully keep cached values & stay online
	fakeNow = fakeNow.Add(11 * time.Minute) // expire both 5m analytics & 10m price cache
	mu.Lock()
	failAnalytics = true
	failPrices = true
	mu.Unlock()
	snapErr := collectAndSet()
	if snapErr.Antigravity.Status != "online" || snapErr.Antigravity.CPAMPStatus != "ok" {
		t.Fatalf("analytics error must not degrade pool: status=%s cpamp=%s", snapErr.Antigravity.Status, snapErr.Antigravity.CPAMPStatus)
	}
	if snapErr.Antigravity.Summary.WeightedCacheHitRate == nil || *snapErr.Antigravity.Summary.WeightedCacheHitRate != 92.0 {
		t.Fatalf("analytics error should retain last cached hit rate 92.0, got %v", snapErr.Antigravity.Summary.WeightedCacheHitRate)
	}
}

func TestMultiAccountWeightedCacheSummaryAndSourceFallback(t *testing.T) {
	tmpAuths := t.TempDir()
	fileA := "ag-alpha.json"
	fileB := "ag-beta.json"
	if err := os.WriteFile(filepath.Join(tmpAuths, fileA), []byte(`{"type":"antigravity","disabled":false,"email":"alpha@example.invalid"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpAuths, fileB), []byte(`{"type":"antigravity","disabled":false,"email":"beta@example.invalid"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	idxA := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", fileA)
	idxB := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", fileB)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/management/auth-files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{"name": fileA, "provider": "antigravity", "auth_index": idxA, "disabled": false},
					{"name": fileB, "provider": "antigravity", "auth_index": idxB, "disabled": false},
				},
			})
		case "/v0/management/monitoring/account-history":
			var req cpampHistoryReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			items := make([]map[string]any, 0, len(req.Accounts))
			for _, a := range req.Accounts {
				items = append(items, map[string]any{
					"row_key":        a.RowKey,
					"matched":        true,
					"total_requests": 100,
					"success_calls":  99,
					"failure_calls":  1,
					"total_tokens":   5_000_000,
					"total_cost":     10.0,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case "/v0/management/monitoring/account-window-usage":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		case "/v0/management/model-prices":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"prices": map[string]any{
					"gemini-4-neon": map[string]any{"prompt": 3.0, "cacheRead": 0.15},
				},
			})
		case "/v0/management/monitoring/analytics":
			var req cpampAnalyticsReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.FromMs == 1 {
				// Account A matched via auth_indices (80% hit of 10M -> 8M cached, saved $22.80)
				// Account B matched via normalized source path fallback (50% hit of 2M -> 1M cached, saved $2.85)
				// Pool weighted: 9M / 12M = 75.0%, total saved = $25.65
				_ = json.NewEncoder(w).Encode(map[string]any{
					"account_stats": []map[string]any{
						{
							"auth_indices":      []string{idxA},
							"input_tokens":      10_000_000,
							"cache_read_tokens": 8_000_000,
							"models":            []map[string]any{{"model": "gemini-4-neon", "input_tokens": 10_000_000, "cache_read_tokens": 8_000_000}},
						},
						{
							"sources":           []string{"/root/.cli-proxy-api/" + fileB},
							"input_tokens":      2_000_000,
							"cache_read_tokens": 1_000_000,
							"models":            []map[string]any{{"model": "gemini-4-neon", "input_tokens": 2_000_000, "cache_read_tokens": 1_000_000}},
						},
					},
				})
				return
			}
			// 24h: A = 900k/1M, B = 100k/1M -> weighted = 1M/2M = 50%
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account_stats": []map[string]any{
					{
						"auth_indices":      []string{idxA},
						"input_tokens":      1_000_000,
						"cache_read_tokens": 900_000,
					},
					{
						"sources":           []string{fileB},
						"input_tokens":      1_000_000,
						"cache_read_tokens": 100_000,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewCPACollector(CPAConfig{
		AuthsDir:         tmpAuths,
		ContainerAuthDir: "/root/.cli-proxy-api",
		CPAMPBaseURL:     srv.URL,
		AdminKeyEnv:      "test-admin-key",
	})
	pool := c.Collect(context.Background())
	if len(pool.Accounts) != 2 {
		t.Fatalf("accounts = %d, want 2", len(pool.Accounts))
	}
	if pool.Summary.WeightedCacheHitRate == nil || *pool.Summary.WeightedCacheHitRate != 75.0 {
		t.Fatalf("WeightedCacheHitRate = %v, want 75.0", pool.Summary.WeightedCacheHitRate)
	}
	if pool.Summary.WeightedCacheHitRate24h == nil || *pool.Summary.WeightedCacheHitRate24h != 50.0 {
		t.Fatalf("WeightedCacheHitRate24h = %v, want 50.0", pool.Summary.WeightedCacheHitRate24h)
	}
	if math.Abs(pool.Summary.TotalCacheSavedCost-25.65) > 1e-6 {
		t.Fatalf("TotalCacheSavedCost = %v, want 25.65", pool.Summary.TotalCacheSavedCost)
	}
	// Ensure zero leakage of real identifiers in serialized DTO
	raw, _ := json.Marshal(pool)
	s := string(raw)
	for _, forbidden := range []string{idxA, idxB, fileA, fileB, "alpha@example.invalid", "beta@example.invalid"} {
		if len(forbidden) > 0 && bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("public pool DTO leaked sensitive token %q: %s", forbidden, s)
		}
	}
}

func TestSanitizeHistoryPointsAndTransientResetGlitches(t *testing.T) {
	const (
		dur7d int64 = 7 * 86400
		dur5h int64 = 5 * 3600
	)
	base := int64(1796000000)

	t.Run("mid-cycle 100% glitch with shifted non-full reset_at is purified after recovery", func(t *testing.T) {
		oldReset := base + 2*86400
		realCycleStart := base + 6*3600
		realReset := realCycleStart + dur7d
		glitchT := realCycleStart + 38*3600 + 45*60
		glitchReset := realReset + 5*3600 + 18*60 // shifted +5h18m, leaving ~5.61d (< 7d)

		pts := []lampHistoryPoint{
			{T: realCycleStart - 900, R: 7.411, X: oldReset},
			{T: realCycleStart + 600, R: 98.940, X: realReset}, // real early reset
			{T: glitchT - 1800, R: 66.792, X: realReset},
			{T: glitchT - 900, R: 66.304, X: realReset},
			{T: glitchT, R: 100.000, X: glitchReset}, // transient midnight glitch!
			{T: glitchT + 210, R: 65.993, X: realReset},
			{T: glitchT + 900, R: 65.861, X: realReset},
			{T: glitchT + 4*3600, R: 64.922, X: realReset},
		}

		nowSec := glitchT + 4*3600 + 60
		c := NewCPACollector(CPAConfig{})
		c.nowFn = func() time.Time { return time.Unix(nowSec, 0) }
		c.histStore = &cpaHistoryStore{
			UpdatedAtSec: nowSec,
			Accounts: map[string]*cpaAccountHistoryStore{
				"ag-ultra-1": {
					PublicID: "ag-ultra-1",
					Tier:     "Ultra",
					Windows: map[string]*cpaWindowHistory{
						"gemini_weekly": {
							Key:             "gemini_weekly",
							Group:           "gemini",
							Label:           "Gemini",
							WindowKind:      "7d",
							DurationSeconds: dur7d,
							Remaining:       64.922,
							ResetSec:        realReset,
							RawResetSec:     realReset,
							ObservedSec:     glitchT + 4*3600,
							Points:          pts,
						},
					},
				},
			},
		}

		resp, ok := c.GetAccountHistory("ag-ultra-1", "7d", "8d")
		if !ok || len(resp.Series) != 1 {
			t.Fatalf("GetAccountHistory failed: ok=%v resp=%+v", ok, resp)
		}
		s := resp.Series[0]

		// Only the real cycle reset must remain; fake glitch reset must be eliminated.
		if len(s.CycleResets) != 1 || s.CycleResets[0] != realCycleStart+600 {
			t.Fatalf("CycleResets = %v, want [%d]", s.CycleResets, realCycleStart+600)
		}
		// No 100% spike point may remain in returned Points.
		for _, pt := range s.Points {
			if int64(pt[0]) == glitchT || pt[1] >= 99.999 {
				t.Fatalf("glitch spike leaked into Points: %v", pt)
			}
		}
		// Effective resets must transition strictly oldReset -> realReset with no glitchReset blip.
		if len(s.Resets) != 2 || s.Resets[0][1] != oldReset || s.Resets[1][1] != realReset {
			t.Fatalf("Resets = %v, want 2 clean entries [%d, %d]", s.Resets, oldReset, realReset)
		}
	})

	t.Run("multi-point unopened 100% glitch burst is purified after recovery", func(t *testing.T) {
		reset1 := base + 5*86400
		pts := []lampHistoryPoint{
			{T: base, R: 44.597, X: reset1},
			{T: base + 900, R: 44.466, X: reset1},
			{T: base + 1560, R: 100.000, X: base + 1560 + dur7d}, // unopened glitch #1
			{T: base + 1800, R: 100.000, X: base + 1800 + dur7d}, // unopened glitch #2
			{T: base + 13*3600, R: 46.606, X: reset1},            // recovers to original reset1
			{T: base + 14*3600, R: 46.158, X: reset1},
		}
		clean, trimmed := sanitizeHistoryPoints(pts, base+15*3600, dur7d)
		if trimmed {
			t.Fatalf("expected post-recovery purification (tailTrimmed=false), got true")
		}
		if len(clean) != 4 {
			t.Fatalf("len(clean) = %d, want 4: %+v", len(clean), clean)
		}
		for _, p := range clean {
			if p.R >= 99.999 {
				t.Fatalf("unopened glitch point remained: %+v", p)
			}
		}
	})

	t.Run("same-reset_at spike reverts vs persistent refill preserved", func(t *testing.T) {
		reset1 := base + 5*86400
		spikePts := []lampHistoryPoint{
			{T: base, R: 66.3, X: reset1},
			{T: base + 900, R: 100.0, X: reset1},
			{T: base + 1200, R: 65.9, X: reset1},
		}
		cleanSpike, _ := sanitizeHistoryPoints(spikePts, base+1800, dur7d)
		if len(cleanSpike) != 2 || cleanSpike[0].R != 66.3 || cleanSpike[1].R != 65.9 {
			t.Fatalf("same-reset spike not removed: %+v", cleanSpike)
		}

		// Real persistent refill (stays 100% across >= 15m) must NOT be stripped.
		refillPts := []lampHistoryPoint{
			{T: base, R: 1.01, X: reset1},
			{T: base + 900, R: 100.0, X: reset1},
			{T: base + 1800, R: 100.0, X: reset1},
			{T: base + 2700, R: 100.0, X: reset1},
		}
		cleanRefill, trimmed := sanitizeHistoryPoints(refillPts, base+3600, dur7d)
		if trimmed || len(cleanRefill) != 4 {
			t.Fatalf("persistent refill wrongly altered: trimmed=%v len=%d pts=%+v", trimmed, len(cleanRefill), cleanRefill)
		}
	})

	t.Run("unconfirmed premature tail glitches are suppressed before recovery arrives", func(t *testing.T) {
		realReset := base + 5*86400 + 10*3600
		anchorT := base + 3600

		cases := []struct {
			name string
			tail []lampHistoryPoint
		}{
			{
				name: "shifted incomplete reset_at at tail (12/03 signature)",
				tail: []lampHistoryPoint{
					{T: anchorT + 900, R: 100.0, X: realReset + 5*3600 + 18*60},
				},
			},
			{
				name: "unchanged old reset_at on premature 100% tail",
				tail: []lampHistoryPoint{
					{T: anchorT + 900, R: 100.0, X: realReset},
				},
			},
			{
				name: "missing reset_at on premature 100% tail",
				tail: []lampHistoryPoint{
					{T: anchorT + 900, R: 100.0, X: 0},
				},
			},
			{
				name: "2-point unopened sliding 100% burst within <10m at tail",
				tail: []lampHistoryPoint{
					{T: anchorT + 660, R: 100.0, X: anchorT + 660 + dur7d},
					{T: anchorT + 900, R: 100.0, X: anchorT + 900 + dur7d},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pts := append([]lampHistoryPoint{
					{T: anchorT - 900, R: 66.8, X: realReset},
					{T: anchorT, R: 66.304, X: realReset},
				}, tc.tail...)
				nowSec := tc.tail[len(tc.tail)-1].T + 30

				clean, trimmed := sanitizeHistoryPoints(pts, nowSec, dur7d)
				if !trimmed || len(clean) != 2 || clean[1].T != anchorT || clean[1].R != 66.304 {
					t.Fatalf("tail glitch not trimmed: trimmed=%v clean=%+v", trimmed, clean)
				}

				// Verify GetAccountHistory also reconciles Remaining/ResetSec/ObservedSec and stable ETag.
				c := NewCPACollector(CPAConfig{})
				c.nowFn = func() time.Time { return time.Unix(nowSec, 0) }
				lastGlitch := tc.tail[len(tc.tail)-1]
				c.histStore = &cpaHistoryStore{
					UpdatedAtSec: nowSec,
					Accounts: map[string]*cpaAccountHistoryStore{
						"ag-ultra-1": {
							PublicID: "ag-ultra-1",
							Tier:     "Ultra",
							Windows: map[string]*cpaWindowHistory{
								"gemini_weekly": {
									Key:             "gemini_weekly",
									Group:           "gemini",
									Label:           "Gemini",
									WindowKind:      "7d",
									DurationSeconds: dur7d,
									Remaining:       lastGlitch.R,
									ResetSec:        lastGlitch.X,
									RawResetSec:     lastGlitch.X,
									ObservedSec:     lastGlitch.T,
									Points:          pts,
								},
							},
						},
					},
				}

				resp1, ok := c.GetAccountHistory("ag-ultra-1", "7d", "8d")
				if !ok || len(resp1.Series) != 1 {
					t.Fatalf("GetAccountHistory failed")
				}
				s := resp1.Series[0]
				if s.Remaining != 66.304 || s.ResetSec != realReset || s.ObservedSec != anchorT || len(s.CycleResets) != 0 {
					t.Fatalf("history tail reconciliation failed: rem=%v reset=%d obs=%d cycleResets=%v", s.Remaining, s.ResetSec, s.ObservedSec, s.CycleResets)
				}
				etag1, err := computeHistorySemanticETag(resp1)
				if err != nil || etag1 == "" {
					t.Fatalf("computeHistorySemanticETag failed: %v", err)
				}

				// Advancing wall-clock time without new samples MUST keep semantic ETag deterministic.
				c.nowFn = func() time.Time { return time.Unix(nowSec+1800, 0) }
				c.histStore.UpdatedAtSec = nowSec + 1800
				resp2, _ := c.GetAccountHistory("ag-ultra-1", "7d", "8d")
				etag2, _ := computeHistorySemanticETag(resp2)
				if etag1 != etag2 {
					t.Fatalf("semantic ETag drifted during tail-glitch hold: %q != %q", etag1, etag2)
				}
			})
		}
	})

	t.Run("real resets (on-time, sleep-wake, early consumed, confirmed early unopened) are never suppressed", func(t *testing.T) {
		// 1. On-time 5h reset at tail
		r1 := base + 3600
		r2 := r1 + dur5h
		onTimePts := []lampHistoryPoint{
			{T: r1 - 30, R: 72.5, X: r1},
			{T: r1 + 30, R: 100.0, X: r2},
		}
		if clean, trimmed := sanitizeHistoryPoints(onTimePts, r1+60, dur5h); trimmed || len(clean) != 2 {
			t.Fatalf("on-time reset wrongly trimmed: trimmed=%v clean=%+v", trimmed, clean)
		}

		// 2. Sleep/wake reset across a multi-hour gap
		sleepWakePts := []lampHistoryPoint{
			{T: r1 - 1800, R: 40.0, X: r1},
			{T: r1 + 8*3600, R: 100.0, X: r1 + 8*3600 + dur5h},
		}
		if clean, trimmed := sanitizeHistoryPoints(sleepWakePts, r1+8*3600+30, dur5h); trimmed || len(clean) != 2 {
			t.Fatalf("sleep/wake reset wrongly trimmed: trimmed=%v clean=%+v", trimmed, clean)
		}

		// 3. Real early reset with full-cycle reset_at and immediate consumption (12/01 pattern)
		oldWeeklyReset := base + 2*86400
		newWeeklyStart := base + 3600
		newWeeklyReset := newWeeklyStart + dur7d - 600
		earlyConsumedPts := []lampHistoryPoint{
			{T: newWeeklyStart - 900, R: 7.411, X: oldWeeklyReset},
			{T: newWeeklyStart, R: 98.940, X: newWeeklyReset},
		}
		if clean, trimmed := sanitizeHistoryPoints(earlyConsumedPts, newWeeklyStart+30, dur7d); trimmed || len(clean) != 2 {
			t.Fatalf("real early consumed reset wrongly trimmed: trimmed=%v clean=%+v", trimmed, clean)
		}

		// 4. Real early reset to unopened 100% once confirmed 15m later
		earlyUnopenedConfirmed := []lampHistoryPoint{
			{T: newWeeklyStart - 900, R: 55.5, X: oldWeeklyReset},
			{T: newWeeklyStart, R: 100.0, X: newWeeklyStart + dur7d},
			{T: newWeeklyStart + 900, R: 100.0, X: newWeeklyStart + 900 + dur7d},
		}
		if clean, trimmed := sanitizeHistoryPoints(earlyUnopenedConfirmed, newWeeklyStart+930, dur7d); trimmed || len(clean) != 3 {
			t.Fatalf("confirmed early unopened reset wrongly trimmed: trimmed=%v clean=%+v", trimmed, clean)
		}
	})

	t.Run("reconcileLiveWindowsWithHistory protects live snapshot window against tail glitch", func(t *testing.T) {
		realReset := base + 5*86400
		anchorT := base + 3600
		glitchT := anchorT + 900
		glitchReset := realReset + 5*3600 + 18*60

		acc := &internalCPAAccount{
			publicID: "ag-ultra-1",
			windows: []internalCPAWindow{
				{
					key:              "gemini_weekly",
					durationSeconds:  dur7d,
					remainingPercent: 100.0,
					resetAtMs:        glitchReset * 1000,
					observedAtMs:     glitchT * 1000,
				},
			},
		}
		collected := map[string]map[string][]lampHistoryPoint{
			"ag-ultra-1": {
				"gemini_weekly": {
					{T: anchorT - 900, R: 66.8, X: realReset},
					{T: anchorT, R: 66.304, X: realReset},
					{T: glitchT, R: 100.0, X: glitchReset},
				},
			},
		}

		reconcileLiveWindowsWithHistory([]*internalCPAAccount{acc}, collected, glitchT+30, (glitchT+30)*1000)
		w := acc.windows[0]
		if w.remainingPercent != 66.304 || w.resetAtMs != realReset*1000 || w.observedAtMs != anchorT*1000 {
			t.Fatalf("live window not reconciled from tail glitch: rem=%v resetMs=%d obsMs=%d", w.remainingPercent, w.resetAtMs, w.observedAtMs)
		}
	})
}

func TestAntigravityModelUsageAggregationWhitelistAndDeterminism(t *testing.T) {
	t.Run("single-account dedup, whitelist isolation, pricing variants, rounding & deterministic sort", func(t *testing.T) {
		tmpAuths := t.TempDir()
		activeFile := "ag-active-1.json"
		disabledFile := "ag-disabled-2.json"
		if err := os.WriteFile(filepath.Join(tmpAuths, activeFile), []byte(`{"type":"antigravity","disabled":false,"email":"active-user@example.invalid","project_id":"proj-active-001"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpAuths, disabledFile), []byte(`{"type":"antigravity","disabled":true,"email":"active-user@example.invalid","project_id":"proj-disabled-002"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		activeIdx := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", activeFile)
		disabledIdx := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", disabledFile)

		var analyticsReqs []cpampAnalyticsReq
		var mu sync.Mutex
		var reverseOrder atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v0/management/auth-files":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"name": activeFile, "provider": "antigravity", "auth_index": activeIdx, "disabled": false},
						{"name": disabledFile, "provider": "antigravity", "auth_index": disabledIdx, "disabled": true},
					},
				})
			case "/v0/management/monitoring/account-history":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{
							"row_key":        "ag-row-0",
							"matched":        true,
							"total_requests": 420,
							"success_calls":  415,
							"failure_calls":  5,
							"total_tokens":   25_000_000,
							"total_cost":     40.5,
						},
					},
				})
			case "/v0/management/monitoring/account-window-usage":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			case "/v0/management/model-prices":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"prices": map[string]any{
						"gemini-4-neon":            map[string]any{"prompt": 3.0, "cacheRead": 0.15},
						"gemini-3.8-flash-tiered":  map[string]any{"prompt": 0.6, "cacheRead": 0.06},
						"gemini-4-hydrogen-xhigh":  map[string]any{"prompt": 4.0, "cacheRead": 0.40},
						"gemini-4-hydrogen":        map[string]any{"prompt": 2.5, "cacheRead": 0.25},
						"gemini-3.1-flash-image":   map[string]any{"prompt": 0.5, "cache": 0}, // unconfigured cacheRead -> $0 saved
					},
				})
			case "/v0/management/monitoring/analytics":
				var req cpampAnalyticsReq
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, "bad req", http.StatusBadRequest)
					return
				}
				mu.Lock()
				analyticsReqs = append(analyticsReqs, req)
				mu.Unlock()

				modelsAll := []map[string]any{
					// Duplicate casing/whitespace for gemini-4-neon -> must merge cleanly
					{
						"model": "  Gemini-4-Neon ", "calls": 100, "success_calls": 98, "failure_calls": 2,
						"input_tokens": 2_000_000, "cached_tokens": 200_000, "cache_read_tokens": 1_400_000,
						"total_tokens": 2_500_000, "cost": 4.126,
					},
					{
						"model": "gemini-4-neon", "calls": 50, "success_calls": 49, "failure_calls": 1,
						"input_tokens": 1_000_000, "cached_tokens": 0, "cache_read_tokens": 800_000,
						"total_tokens": 1_200_000, "cost": 2.005,
					},
					// Independent pricing variants MUST NOT be merged!
					{
						"model": "gemini-4-hydrogen-xhigh", "calls": 40, "success_calls": 40, "failure_calls": 0,
						"input_tokens": 1_000_000, "cached_tokens": 100_000, "cache_read_tokens": 1_200_000, // overflow -> clamp to 100% & 1M saved
						"total_tokens": 1_500_000, "cost": 6.004,
					},
					{
						"model": "gemini-4-hydrogen", "calls": 40, "success_calls": 39, "failure_calls": 1,
						"input_tokens": 500_000, "cached_tokens": 0, "cache_read_tokens": 0, // 0% hit rate (non-nil 0)
						"total_tokens": 900_000, "cost": 1.25,
					},
					// Tie on requests=40 AND total_tokens=900_000 -> model ASC puts gemini-3.8-flash-tiered before gemini-4-hydrogen
					{
						"model": "gemini-3.8-flash-tiered", "calls": 40, "success_calls": 40, "failure_calls": 0,
						"input_tokens": 0, "cached_tokens": 0, "cache_read_tokens": 0, // input=0 -> nil CacheHitRate
						"total_tokens": 900_000, "cost": 0.45,
					},
					// Zero requests & zero tokens -> MUST be filtered out
					{
						"model": "ghost-zero-model", "calls": 0, "total_tokens": 0, "cost": 0,
					},
				}
				if reverseOrder.Load() {
					for i, j := 0, len(modelsAll)-1; i < j; i, j = i+1, j-1 {
						modelsAll[i], modelsAll[j] = modelsAll[j], modelsAll[i]
					}
				}

				if req.FromMs == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"generated_at_ms": req.ToMs,
						"account_stats": []map[string]any{
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{activeIdx},
								"account_snapshot":       "active-user@example.invalid",
								"input_tokens":           4_500_000,
								"cached_tokens":          300_000,
								"cache_read_tokens":      3_400_000,
								"last_seen_ms":           req.ToMs - 1000,
								"models":                 modelsAll,
							},
							// Disabled credential sharing the SAME email -> MUST be rejected!
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{disabledIdx},
								"sources":                []string{disabledFile},
								"account_snapshot":       "active-user@example.invalid",
								"input_tokens":           9_000_000,
								"cache_read_tokens":      9_000_000,
								"models": []map[string]any{
									{"model": "disabled-leak-model", "calls": 999, "total_tokens": 9_000_000, "cost": 99.0},
								},
							},
							// Removed historical account -> MUST be rejected!
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{"deadbeef00001111"},
								"models": []map[string]any{
									{"model": "removed-leak-model", "calls": 888, "total_tokens": 8_000_000, "cost": 88.0},
								},
							},
							// Non-AG provider sharing the SAME email (no auth_indices/sources) -> MUST be rejected!
							{
								"auth_provider_snapshot": "codex",
								"account_snapshot":       "active-user@example.invalid",
								"models": []map[string]any{
									{"model": "codex-leak-model", "calls": 777, "total_tokens": 7_000_000, "cost": 77.0},
								},
							},
						},
					})
					return
				}
				// 24h response
				_ = json.NewEncoder(w).Encode(map[string]any{
					"generated_at_ms": req.ToMs,
					"account_stats": []map[string]any{
						{
							"auth_provider_snapshot": "antigravity",
							"auth_indices":           []string{activeIdx},
							"input_tokens":           500_000,
							"cache_read_tokens":      450_000,
							"last_seen_ms":           req.ToMs - 500,
							"models": []map[string]any{
								{
									"model": "gemini-4-neon", "calls": 25, "success_calls": 25, "failure_calls": 0,
									"input_tokens": 500_000, "cache_read_tokens": 450_000,
									"total_tokens": 650_000, "cost": 1.116,
								},
							},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
		c1 := NewCPACollector(CPAConfig{
			AuthsDir:         tmpAuths,
			ContainerAuthDir: "/root/.cli-proxy-api",
			CPAMPBaseURL:     srv.URL,
			AdminKeyEnv:      "test-admin-key",
		})
		c1.nowFn = func() time.Time { return now }

		pool1 := c1.Collect(context.Background())

		// Verify upstream request filter strictly sent providers=["antigravity"] and ONLY activeIdx
		mu.Lock()
		reqsCopy := append([]cpampAnalyticsReq(nil), analyticsReqs...)
		mu.Unlock()
		if len(reqsCopy) != 2 {
			t.Fatalf("analytics request count = %d, want 2 (zero extra requests)", len(reqsCopy))
		}
		for _, r := range reqsCopy {
			if len(r.Filters.Providers) != 1 || r.Filters.Providers[0] != "antigravity" {
				t.Fatalf("filters.providers = %v, want [antigravity]", r.Filters.Providers)
			}
			if len(r.Filters.AuthIndices) != 1 || r.Filters.AuthIndices[0] != activeIdx {
				t.Fatalf("filters.auth_indices = %v, want [%s]", r.Filters.AuthIndices, activeIdx)
			}
		}

		// Verify single-account dedup rule: Summary has ModelUsage*, Accounts[0].History.ModelUsage* MUST be nil
		if len(pool1.Accounts) != 1 {
			t.Fatalf("active accounts = %d, want 1", len(pool1.Accounts))
		}
		if pool1.Accounts[0].History.ModelUsage != nil || pool1.Accounts[0].History.ModelUsage24h != nil {
			t.Fatalf("single-account dedup violated: account history must have nil ModelUsage*, got all=%+v 24h=%+v",
				pool1.Accounts[0].History.ModelUsage, pool1.Accounts[0].History.ModelUsage24h)
		}

		gotAll := pool1.Summary.ModelUsage
		if len(gotAll) != 4 {
			t.Fatalf("len(Summary.ModelUsage) = %d, want 4: %+v", len(gotAll), gotAll)
		}

		// Exact deterministic order:
		// 0: gemini-4-neon (req=150, tok=3_700_000)
		// 1: gemini-4-hydrogen-xhigh (req=40, tok=1_500_000)
		// 2: gemini-3.8-flash-tiered (req=40, tok=900_000, model ASC < gemini-4-hydrogen)
		// 3: gemini-4-hydrogen (req=40, tok=900_000)
		wantOrder := []string{"gemini-4-neon", "gemini-4-hydrogen-xhigh", "gemini-3.8-flash-tiered", "gemini-4-hydrogen"}
		for i, wantM := range wantOrder {
			if gotAll[i].Model != wantM {
				t.Fatalf("Summary.ModelUsage[%d].Model = %q, want %q (all=%+v)", i, gotAll[i].Model, wantM, gotAll)
			}
		}

		// Check merged gemini-4-neon stats:
		// requests=150, succ=147, fail=3, tok=3_700_000, cost=round2(6.131)=6.13
		// input=3_000_000, cached=2_400_000 -> hit=80.0%, saved=round2(2.4*(3.0-0.15))=6.84
		m0 := gotAll[0]
		if m0.Requests != 150 || m0.SuccessCalls != 147 || m0.FailureCalls != 3 || m0.TotalTokens != 3_700_000 || m0.Cost != 6.13 {
			t.Fatalf("merged gemini-4-neon mismatch: %+v", m0)
		}
		if m0.CacheHitRate == nil || *m0.CacheHitRate != 80.0 || m0.CacheSavedCost != 6.84 {
			t.Fatalf("merged gemini-4-neon cache mismatch: rate=%v saved=%v, want 80.0 / 6.84", m0.CacheHitRate, m0.CacheSavedCost)
		}

		// Check overflow clamp on gemini-4-hydrogen-xhigh: hit=100.0%, saved=round2(1.0*(4.0-0.4))=3.60, cost=6.0
		m1 := gotAll[1]
		if m1.CacheHitRate == nil || *m1.CacheHitRate != 100.0 || m1.CacheSavedCost != 3.60 || m1.Cost != 6.0 {
			t.Fatalf("clamped gemini-4-hydrogen-xhigh mismatch: %+v", m1)
		}

		// Check input==0 on gemini-3.8-flash-tiered -> CacheHitRate nil
		m2 := gotAll[2]
		if m2.CacheHitRate != nil || m2.CacheSavedCost != 0 {
			t.Fatalf("gemini-3.8-flash-tiered expected nil CacheHitRate and 0 saved, got %+v", m2)
		}

		// Check input>0, cached==0 on gemini-4-hydrogen -> CacheHitRate non-nil 0.0
		m3 := gotAll[3]
		if m3.CacheHitRate == nil || *m3.CacheHitRate != 0.0 || m3.CacheSavedCost != 0 {
			t.Fatalf("gemini-4-hydrogen expected 0.0 CacheHitRate, got %+v", m3)
		}

		// Check 24h model usage
		if len(pool1.Summary.ModelUsage24h) != 1 || pool1.Summary.ModelUsage24h[0].Model != "gemini-4-neon" || pool1.Summary.ModelUsage24h[0].Cost != 1.12 {
			t.Fatalf("unexpected Summary.ModelUsage24h: %+v", pool1.Summary.ModelUsage24h)
		}
		if pool1.Summary.ModelUsage24h[0].CacheHitRate == nil || *pool1.Summary.ModelUsage24h[0].CacheHitRate != 90.0 || pool1.Summary.ModelUsage24h[0].CacheSavedCost != 1.28 {
			t.Fatalf("unexpected 24h cache metrics: %+v", pool1.Summary.ModelUsage24h[0])
		}

		// Verify zero leakage of leaked models, sensitive tokens, or last_seen_ms
		rawDTO, _ := json.Marshal(pool1)
		for _, forbidden := range []string{
			"disabled-leak-model", "removed-leak-model", "codex-leak-model", "ghost-zero-model",
			"active-user@example.invalid", activeFile, disabledFile, activeIdx, disabledIdx, "proj-active-001", "last_seen_ms",
		} {
			if bytes.Contains(rawDTO, []byte(forbidden)) {
				t.Fatalf("DTO leaked forbidden token %q: %s", forbidden, string(rawDTO))
			}
		}

		// Determinism & semantic ETag stability when upstream returns models in reversed order
		reverseOrder.Store(true)
		c2 := NewCPACollector(CPAConfig{
			AuthsDir:         tmpAuths,
			ContainerAuthDir: "/root/.cli-proxy-api",
			CPAMPBaseURL:     srv.URL,
			AdminKeyEnv:      "test-admin-key",
		})
		c2.nowFn = func() time.Time { return now.Add(30 * time.Second) }
		pool2 := c2.Collect(context.Background())

		st1, st2 := &BoardState{}, &BoardState{}
		st1.Set(Snapshot{GeneratedAtMs: now.UnixMilli(), RefreshIntervalSeconds: 15, Antigravity: pool1})
		st2.Set(Snapshot{GeneratedAtMs: now.Add(30 * time.Second).UnixMilli(), RefreshIntervalSeconds: 15, Antigravity: pool2})
		for _, view := range []string{snapshotViewFull, snapshotViewSummary, snapshotViewCompact, snapshotViewTUI} {
			v1, _ := st1.GetView(view)
			v2, _ := st2.GetView(view)
			if v1.etag != v2.etag {
				t.Fatalf("view=%s semantic ETag drifted on reversed upstream model order: %q != %q", view, v1.etag, v2.etag)
			}
		}
	})

	t.Run("multi-account populates independent per-account History.ModelUsage* and weighted Summary.ModelUsage*", func(t *testing.T) {
		tmpAuths := t.TempDir()
		fileA := "ag-multi-a.json"
		fileB := "ag-multi-b.json"
		if err := os.WriteFile(filepath.Join(tmpAuths, fileA), []byte(`{"type":"antigravity","disabled":false,"email":"a@example.invalid"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpAuths, fileB), []byte(`{"type":"antigravity","disabled":false,"email":"b@example.invalid"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		idxA := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", fileA)
		idxB := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", fileB)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v0/management/auth-files":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"name": fileA, "provider": "antigravity", "auth_index": idxA, "disabled": false},
						{"name": fileB, "provider": "antigravity", "auth_index": idxB, "disabled": false},
					},
				})
			case "/v0/management/monitoring/account-history":
				var req cpampHistoryReq
				_ = json.NewDecoder(r.Body).Decode(&req)
				items := make([]map[string]any, 0, len(req.Accounts))
				for _, a := range req.Accounts {
					items = append(items, map[string]any{
						"row_key": a.RowKey, "matched": true,
						"total_requests": 100, "success_calls": 100, "total_tokens": 5_000_000, "total_cost": 10.0,
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			case "/v0/management/monitoring/account-window-usage":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			case "/v0/management/model-prices":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"prices": map[string]any{
						"gemini-4-neon": map[string]any{"prompt": 3.0, "cacheRead": 0.15},
					},
				})
			case "/v0/management/monitoring/analytics":
				var req cpampAnalyticsReq
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.FromMs == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"account_stats": []map[string]any{
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{idxA},
								"models": []map[string]any{
									{"model": "gemini-4-neon", "calls": 60, "success_calls": 59, "failure_calls": 1, "input_tokens": 10_000_000, "cache_read_tokens": 8_000_000, "total_tokens": 12_000_000, "cost": 10.0},
								},
							},
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{idxB},
								"models": []map[string]any{
									{"model": "gemini-4-neon", "calls": 40, "success_calls": 40, "failure_calls": 0, "input_tokens": 2_000_000, "cache_read_tokens": 1_000_000, "total_tokens": 3_000_000, "cost": 5.0},
									{"model": "claude-sonnet-4-6", "calls": 20, "success_calls": 20, "total_tokens": 1_000_000, "cost": 4.0},
								},
							},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"account_stats": []map[string]any{
						{
							"auth_provider_snapshot": "antigravity",
							"auth_indices":           []string{idxA},
							"models": []map[string]any{
								{"model": "gemini-4-neon", "calls": 10, "success_calls": 10, "input_tokens": 1_000_000, "cache_read_tokens": 900_000, "total_tokens": 1_200_000, "cost": 1.5},
							},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := NewCPACollector(CPAConfig{
			AuthsDir:         tmpAuths,
			ContainerAuthDir: "/root/.cli-proxy-api",
			CPAMPBaseURL:     srv.URL,
			AdminKeyEnv:      "test-admin-key",
		})
		pool := c.Collect(context.Background())

		if len(pool.Accounts) != 2 {
			t.Fatalf("accounts = %d, want 2", len(pool.Accounts))
		}
		// Pool Summary.ModelUsage merges both accounts with weighted hit rate: 9M / 12M = 75.0%, saved = 9M * 2.85 / 1M = 25.65
		if len(pool.Summary.ModelUsage) != 2 {
			t.Fatalf("Summary.ModelUsage len = %d, want 2", len(pool.Summary.ModelUsage))
		}
		neon := pool.Summary.ModelUsage[0]
		if neon.Model != "gemini-4-neon" || neon.Requests != 100 || neon.SuccessCalls != 99 || neon.FailureCalls != 1 || neon.TotalTokens != 15_000_000 || neon.Cost != 15.0 {
			t.Fatalf("merged pool gemini-4-neon mismatch: %+v", neon)
		}
		if neon.CacheHitRate == nil || *neon.CacheHitRate != 75.0 || neon.CacheSavedCost != 25.65 {
			t.Fatalf("merged pool gemini-4-neon weighted cache mismatch: %+v", neon)
		}

		// Both accounts must carry their independent History.ModelUsage in full snapshot
		foundA, foundB := false, false
		for _, acc := range pool.Accounts {
			if len(acc.History.ModelUsage) == 1 && acc.History.ModelUsage[0].Requests == 60 {
				foundA = true
				if len(acc.History.ModelUsage24h) != 1 || acc.History.ModelUsage24h[0].Requests != 10 {
					t.Fatalf("account A 24h model usage mismatch: %+v", acc.History.ModelUsage24h)
				}
			}
			if len(acc.History.ModelUsage) == 2 && acc.History.ModelUsage[0].Requests == 40 {
				foundB = true
				if acc.History.ModelUsage24h != nil {
					t.Fatalf("account B expected nil 24h model usage, got %+v", acc.History.ModelUsage24h)
				}
			}
		}
		if !foundA || !foundB {
			t.Fatalf("expected independent per-account ModelUsage for both accounts, foundA=%v foundB=%v accs=%+v", foundA, foundB, pool.Accounts)
		}
	})
}

func TestAntigravityCycleSynced5hAnd7dModelUsage(t *testing.T) {
	t.Run("distinct bucket cycle starts, dormant/stale zeroing, Pro Argon isolation & multi-account merge", func(t *testing.T) {
		tmpAuths := t.TempDir()
		tmpLamp := t.TempDir()

		ultraFile := "ag-ultra-cycle.json"
		proFile := "ag-pro-cycle.json"
		if err := os.WriteFile(filepath.Join(tmpAuths, ultraFile), []byte(`{"type":"antigravity","disabled":false,"email":"ultra-cycle@example.invalid"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpAuths, proFile), []byte(`{"type":"antigravity","disabled":false,"email":"pro-cycle@example.invalid"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		ultraIdx := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", ultraFile)
		proIdx := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", proFile)

		now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		nowSec := now.Unix()
		const dur5h = 5 * time.Hour
		const dur7d = 7 * 24 * time.Hour

		// Ultra active windows:
		//  - gemini_5h: started 2h ago (rem 85%)
		//  - claude_5h: started 40m ago (rem 92%) -- DIFFERENT cycle start!
		//  - gemini_weekly: started 3d ago (rem 70%)
		//  - claude_weekly: DORMANT unopened 100% (reset = obs + 7d) -> MUST NOT count!
		uG5Start := now.Add(-2 * time.Hour)
		uC5Start := now.Add(-40 * time.Minute)
		uG7Start := now.Add(-3 * 24 * time.Hour)
		uC7Obs := now.Add(-5 * time.Minute)

		// Pro windows:
		//  - gemini_5h: STALE (expired 1h ago) -> MUST NOT count!
		//  - claude_5h: DORMANT unopened 100% -> MUST NOT count!
		//  - gemini_weekly: started 4d ago (rem 60%)
		//  - claude_weekly: started 2d ago (rem 90%)
		//  - argon_weekly: started 1d ago (rem 80%) -- Pro-only independent Argon bucket!
		pG5ResetStale := now.Add(-1 * time.Hour)
		pC5Obs := now.Add(-5 * time.Minute)
		pG7Start := now.Add(-4 * 24 * time.Hour)
		pC7Start := now.Add(-2 * 24 * time.Hour)
		pA7Start := now.Add(-1 * 24 * time.Hour)

		lampState := map[string]any{
			"plans": map[string]any{
				ultraIdx: map[string]any{"plan": "Ultra", "checked": nowSec},
				proIdx:   map[string]any{"plan": "Pro", "checked": nowSec},
			},
			"groups": map[string]any{
				"antigravity:" + ultraIdx + ":antigravity:gemini-models": map[string]any{
					"last_seen": nowSec - 120,
					"windows": map[string]any{
						"gemini-5h":     map[string]any{"remaining": 85.0, "reset": uG5Start.Add(dur5h).Format(time.RFC3339), "last_seen": nowSec - 120},
						"gemini-weekly": map[string]any{"remaining": 70.0, "reset": uG7Start.Add(dur7d).Format(time.RFC3339), "last_seen": nowSec - 120},
					},
				},
				"antigravity:" + ultraIdx + ":antigravity:claude-and-gpt-models": map[string]any{
					"last_seen": nowSec - 120,
					"windows": map[string]any{
						"3p-5h":     map[string]any{"remaining": 92.0, "reset": uC5Start.Add(dur5h).Format(time.RFC3339), "last_seen": nowSec - 120},
						"3p-weekly": map[string]any{"remaining": 100.0, "reset": uC7Obs.Add(dur7d).Format(time.RFC3339), "last_seen": uC7Obs.Unix()},
					},
				},
				"antigravity:" + proIdx + ":antigravity:gemini-models": map[string]any{
					"last_seen": nowSec - 120,
					"windows": map[string]any{
						"gemini-5h":     map[string]any{"remaining": 40.0, "reset": pG5ResetStale.Format(time.RFC3339), "last_seen": nowSec - 7200},
						"gemini-weekly": map[string]any{"remaining": 60.0, "reset": pG7Start.Add(dur7d).Format(time.RFC3339), "last_seen": nowSec - 120},
					},
				},
				"antigravity:" + proIdx + ":antigravity:claude-and-gpt-models": map[string]any{
					"last_seen": nowSec - 120,
					"windows": map[string]any{
						"3p-5h":     map[string]any{"remaining": 100.0, "reset": pC5Obs.Add(dur5h).Format(time.RFC3339), "last_seen": pC5Obs.Unix()},
						"3p-weekly": map[string]any{"remaining": 90.0, "reset": pC7Start.Add(dur7d).Format(time.RFC3339), "last_seen": nowSec - 120},
					},
				},
				"antigravity:" + proIdx + ":antigravity:gemini-4-argon": map[string]any{
					"last_seen": nowSec - 120,
					"windows": map[string]any{
						"gemini-argon-wtu-weekly": map[string]any{"remaining": 80.0, "reset": pA7Start.Add(dur7d).Format(time.RFC3339), "last_seen": nowSec - 120},
					},
				},
			},
		}
		rawLamp, _ := json.Marshal(lampState)
		if err := os.WriteFile(filepath.Join(tmpLamp, "state.json"), rawLamp, 0o644); err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v0/management/auth-files":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"name": ultraFile, "provider": "antigravity", "auth_index": ultraIdx, "disabled": false},
						{"name": proFile, "provider": "antigravity", "auth_index": proIdx, "disabled": false},
					},
				})
			case "/v0/management/monitoring/account-history":
				var req cpampHistoryReq
				_ = json.NewDecoder(r.Body).Decode(&req)
				items := make([]map[string]any, 0, len(req.Accounts))
				for _, a := range req.Accounts {
					items = append(items, map[string]any{
						"row_key": a.RowKey, "matched": true,
						"total_requests": 500, "success_calls": 495, "failure_calls": 5,
						"total_tokens": 20_000_000, "total_cost": 50.0,
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			case "/v0/management/monitoring/account-window-usage":
				var req cpampWindowUsageReq
				_ = json.NewDecoder(r.Body).Decode(&req)
				items := make([]map[string]any, 0, len(req.Windows))
				for _, tgt := range req.Windows {
					// Return 0 for dormant windows (claude_weekly on Ultra, claude_5h on Pro)
					if (tgt.AuthIndex == ultraIdx && tgt.WindowKey == "claude_weekly") ||
						(tgt.AuthIndex == proIdx && tgt.WindowKey == "claude_5h") {
						items = append(items, map[string]any{
							"request_key": tgt.RequestKey, "matched": true,
							"total_requests": 0, "total_tokens": 0, "total_cost": 0,
						})
						continue
					}
					items = append(items, map[string]any{
						"request_key": tgt.RequestKey, "matched": true,
						"total_requests": 10, "total_tokens": 1_000_000, "total_cost": 2.0,
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			case "/v0/management/model-prices":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"prices": map[string]any{
						"gemini-4-neon":     map[string]any{"prompt": 3.0, "cacheRead": 0.15},
						"gemini-4-argon":    map[string]any{"prompt": 4.0, "cacheRead": 0.40},
						"claude-sonnet-4-6": map[string]any{"prompt": 3.0, "cacheRead": 0.30},
						"claude-opus-4-6":   map[string]any{"prompt": 5.0, "cacheRead": 0.50},
					},
				})
			case "/v0/management/monitoring/analytics":
				var req cpampAnalyticsReq
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, "bad req", http.StatusBadRequest)
					return
				}
				switch req.FromMs {
				case uG5Start.UnixMilli():
					// Contains gemini-4-neon, gemini-4-argon (Ultra counts under gemini!),
					// PLUS stale claude-sonnet-4-6 from before uC5Start (MUST BE IGNORED by gemini_5h!)
					// PLUS a disabled/unknown auth_index (MUST BE IGNORED!)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"account_stats": []map[string]any{
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{ultraIdx},
								"models": []map[string]any{
									{"model": " Gemini-4-Neon ", "calls": 30, "success_calls": 29, "failure_calls": 1, "input_tokens": 2_000_000, "cache_read_tokens": 1_800_000, "total_tokens": 2_200_000, "cost": 6.124},
									{"model": "gemini-4-argon", "calls": 5, "success_calls": 5, "input_tokens": 500_000, "cache_read_tokens": 250_000, "total_tokens": 600_000, "cost": 1.5},
									{"model": "claude-sonnet-4-6", "calls": 99, "success_calls": 99, "total_tokens": 9_000_000, "cost": 99.0},
								},
							},
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{"deadbeef99990000"},
								"models": []map[string]any{
									{"model": "gemini-4-neon", "calls": 777, "total_tokens": 77_000_000, "cost": 77.0},
								},
							},
						},
					})
				case uC5Start.UnixMilli():
					// Contains claude-sonnet-4-6 from [uC5Start, now] PLUS gemini calls (MUST BE IGNORED by claude_5h!)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"account_stats": []map[string]any{
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{ultraIdx},
								"models": []map[string]any{
									{"model": "claude-sonnet-4-6", "calls": 12, "success_calls": 12, "input_tokens": 1_000_000, "cache_read_tokens": 800_000, "total_tokens": 1_100_000, "cost": 3.456},
									{"model": "gemini-4-neon", "calls": 10, "success_calls": 10, "total_tokens": 800_000, "cost": 2.0},
								},
							},
						},
					})
				case uG7Start.UnixMilli():
					// Ultra 7d: gemini_weekly active, claude_weekly DORMANT -> claude MUST NOT appear!
					_ = json.NewEncoder(w).Encode(map[string]any{
						"account_stats": []map[string]any{
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{ultraIdx},
								"models": []map[string]any{
									{"model": "gemini-4-neon", "calls": 200, "success_calls": 198, "failure_calls": 2, "input_tokens": 10_000_000, "cache_read_tokens": 9_000_000, "total_tokens": 11_000_000, "cost": 30.0},
									{"model": "gemini-4-argon", "calls": 10, "success_calls": 10, "input_tokens": 1_000_000, "cache_read_tokens": 500_000, "total_tokens": 1_200_000, "cost": 3.0},
									{"model": "claude-sonnet-4-6", "calls": 88, "success_calls": 88, "total_tokens": 8_000_000, "cost": 88.0},
								},
							},
						},
					})
				case pG7Start.UnixMilli():
					// Pro gemini_weekly: MUST include gemini-4-neon, MUST EXCLUDE gemini-4-argon (Pro has argon_weekly!) & claude!
					_ = json.NewEncoder(w).Encode(map[string]any{
						"account_stats": []map[string]any{
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{proIdx},
								"models": []map[string]any{
									{"model": "gemini-4-neon", "calls": 100, "success_calls": 100, "input_tokens": 2_000_000, "cache_read_tokens": 1_000_000, "total_tokens": 2_500_000, "cost": 10.0},
									{"model": "gemini-4-argon", "calls": 999, "success_calls": 999, "total_tokens": 99_000_000, "cost": 999.0},
									{"model": "claude-opus-4-6", "calls": 555, "success_calls": 555, "total_tokens": 55_000_000, "cost": 555.0},
								},
							},
						},
					})
				case pC7Start.UnixMilli():
					// Pro claude_weekly: ONLY claude/gpt models
					_ = json.NewEncoder(w).Encode(map[string]any{
						"account_stats": []map[string]any{
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{proIdx},
								"models": []map[string]any{
									{"model": "claude-opus-4-6", "calls": 25, "success_calls": 24, "failure_calls": 1, "input_tokens": 1_000_000, "cache_read_tokens": 700_000, "total_tokens": 1_200_000, "cost": 8.5},
									{"model": "gemini-4-neon", "calls": 333, "total_tokens": 33_000_000, "cost": 33.0},
								},
							},
						},
					})
				case pA7Start.UnixMilli():
					// Pro argon_weekly: ONLY argon models!
					_ = json.NewEncoder(w).Encode(map[string]any{
						"account_stats": []map[string]any{
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{proIdx},
								"models": []map[string]any{
									{"model": "gemini-4-argon", "calls": 20, "success_calls": 20, "input_tokens": 1_000_000, "cache_read_tokens": 700_000, "total_tokens": 1_100_000, "cost": 4.2},
									{"model": "gemini-4-neon", "calls": 444, "total_tokens": 44_000_000, "cost": 44.0},
								},
							},
						},
					})
				default:
					// All-time & 24h minimal response
					_ = json.NewEncoder(w).Encode(map[string]any{
						"account_stats": []map[string]any{
							{
								"auth_provider_snapshot": "antigravity",
								"auth_indices":           []string{ultraIdx},
								"models": []map[string]any{
									{"model": "gemini-4-neon", "calls": 300, "success_calls": 300, "input_tokens": 15_000_000, "cache_read_tokens": 13_500_000, "total_tokens": 16_000_000, "cost": 45.0},
								},
							},
						},
					})
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := NewCPACollector(CPAConfig{
			AuthsDir:         tmpAuths,
			LamplighterDir:   tmpLamp,
			ContainerAuthDir: "/root/.cli-proxy-api",
			CPAMPBaseURL:     srv.URL,
			AdminKeyEnv:      "test-admin-key",
		})
		c.nowFn = func() time.Time { return now }

		pool := c.Collect(context.Background())
		if len(pool.Accounts) != 2 {
			t.Fatalf("accounts = %d, want 2", len(pool.Accounts))
		}

		// Locate Ultra (#0) and Pro (#1) accounts
		ultraAcc := pool.Accounts[0]
		proAcc := pool.Accounts[1]
		if ultraAcc.Tier != "Ultra" || proAcc.Tier != "Pro" {
			t.Fatalf("unexpected tiers: %s, %s", ultraAcc.Tier, proAcc.Tier)
		}

		// 1. Pro 5h MUST be nil (gemini_5h stale, claude_5h dormant)
		if proAcc.History.ModelUsage5h != nil {
			t.Fatalf("Pro account 5h must be nil (stale + dormant), got %+v", proAcc.History.ModelUsage5h)
		}

		// 2. Ultra 5h & Pool 5h: gemini-4-neon (30 from uG5Start), claude-sonnet-4-6 (12 from uC5Start), gemini-4-argon (5 from uG5Start)
		if len(pool.Summary.ModelUsage5h) != 3 {
			t.Fatalf("Summary.ModelUsage5h len = %d, want 3: %+v", len(pool.Summary.ModelUsage5h), pool.Summary.ModelUsage5h)
		}
		if pool.Summary.ModelUsage5h[0].Model != "gemini-4-neon" || pool.Summary.ModelUsage5h[0].Requests != 30 || pool.Summary.ModelUsage5h[0].Cost != 6.12 {
			t.Fatalf("5h[0] mismatch: %+v", pool.Summary.ModelUsage5h[0])
		}
		if pool.Summary.ModelUsage5h[0].CacheHitRate == nil || *pool.Summary.ModelUsage5h[0].CacheHitRate != 90.0 || pool.Summary.ModelUsage5h[0].CacheSavedCost != 5.13 {
			t.Fatalf("5h[0] cache mismatch: %+v", pool.Summary.ModelUsage5h[0])
		}
		if pool.Summary.ModelUsage5h[1].Model != "claude-sonnet-4-6" || pool.Summary.ModelUsage5h[1].Requests != 12 || pool.Summary.ModelUsage5h[1].Cost != 3.46 {
			t.Fatalf("5h[1] mismatch (must come from uC5Start, NOT uG5Start 99!): %+v", pool.Summary.ModelUsage5h[1])
		}
		if pool.Summary.ModelUsage5h[2].Model != "gemini-4-argon" || pool.Summary.ModelUsage5h[2].Requests != 5 {
			t.Fatalf("5h[2] mismatch (Ultra maps argon under gemini_5h): %+v", pool.Summary.ModelUsage5h[2])
		}
		if len(ultraAcc.History.ModelUsage5h) != 3 {
			t.Fatalf("Ultra per-account 5h len = %d, want 3", len(ultraAcc.History.ModelUsage5h))
		}

		// 3. Ultra 7d: gemini-4-neon (200), gemini-4-argon (10); NO claude-sonnet-4-6 (claude_weekly dormant!)
		if len(ultraAcc.History.ModelUsage7d) != 2 {
			t.Fatalf("Ultra 7d len = %d, want 2 (dormant claude_weekly excluded): %+v", len(ultraAcc.History.ModelUsage7d), ultraAcc.History.ModelUsage7d)
		}
		for _, m := range ultraAcc.History.ModelUsage7d {
			if m.Model == "claude-sonnet-4-6" {
				t.Fatalf("dormant claude_weekly leaked into Ultra 7d: %+v", ultraAcc.History.ModelUsage7d)
			}
		}

		// 4. Pro 7d: gemini-4-neon (100 from pG7Start), claude-opus-4-6 (25 from pC7Start), gemini-4-argon (20 from pA7Start, NOT 999 from pG7Start!)
		if len(proAcc.History.ModelUsage7d) != 3 {
			t.Fatalf("Pro 7d len = %d, want 3: %+v", len(proAcc.History.ModelUsage7d), proAcc.History.ModelUsage7d)
		}
		if proAcc.History.ModelUsage7d[0].Model != "gemini-4-neon" || proAcc.History.ModelUsage7d[0].Requests != 100 {
			t.Fatalf("Pro 7d[0] mismatch: %+v", proAcc.History.ModelUsage7d[0])
		}
		if proAcc.History.ModelUsage7d[1].Model != "claude-opus-4-6" || proAcc.History.ModelUsage7d[1].Requests != 25 {
			t.Fatalf("Pro 7d[1] mismatch: %+v", proAcc.History.ModelUsage7d[1])
		}
		if proAcc.History.ModelUsage7d[2].Model != "gemini-4-argon" || proAcc.History.ModelUsage7d[2].Requests != 20 {
			t.Fatalf("Pro 7d[2] mismatch (must isolate Pro argon_weekly=20, not pG7=999): %+v", proAcc.History.ModelUsage7d[2])
		}

		// 5. Pool Summary 7d merges Ultra + Pro accurately:
		//    - gemini-4-neon: req=200+100=300, tok=13.5M, cost=40.0, hit=(9M+1M)/(10M+2M)=83.33%
		//    - gemini-4-argon: req=10+20=30, tok=2.3M, cost=7.2, hit=(0.5M+0.7M)/(1M+1M)=60.0%
		//    - claude-opus-4-6: req=25, tok=1.2M, cost=8.5
		if len(pool.Summary.ModelUsage7d) != 3 {
			t.Fatalf("Summary.ModelUsage7d len = %d, want 3: %+v", len(pool.Summary.ModelUsage7d), pool.Summary.ModelUsage7d)
		}
		p7Neon := pool.Summary.ModelUsage7d[0]
		if p7Neon.Model != "gemini-4-neon" || p7Neon.Requests != 300 || p7Neon.Cost != 40.0 || p7Neon.CacheHitRate == nil || *p7Neon.CacheHitRate != 83.33 {
			t.Fatalf("pool 7d neon mismatch: %+v", p7Neon)
		}
		p7Argon := pool.Summary.ModelUsage7d[1]
		if p7Argon.Model != "gemini-4-argon" || p7Argon.Requests != 30 || p7Argon.Cost != 7.2 || p7Argon.CacheHitRate == nil || *p7Argon.CacheHitRate != 60.0 {
			t.Fatalf("pool 7d argon mismatch: %+v", p7Argon)
		}
		p7Opus := pool.Summary.ModelUsage7d[2]
		if p7Opus.Model != "claude-opus-4-6" || p7Opus.Requests != 25 || p7Opus.Cost != 8.5 {
			t.Fatalf("pool 7d opus mismatch: %+v", p7Opus)
		}
	})

	t.Run("coalesces identical cycle starts into single query & preserves ETag across idle polls and resets", func(t *testing.T) {
		tmpAuths := t.TempDir()
		tmpLamp := t.TempDir()
		authFile := "ag-coalesce-1.json"
		if err := os.WriteFile(filepath.Join(tmpAuths, authFile), []byte(`{"type":"antigravity","disabled":false,"email":"coalesce@example.invalid"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		authIdx := computeCPAAuthIndex("antigravity", "/root/.cli-proxy-api", authFile)

		baseNow := time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)
		fakeNow := baseNow
		sharedStart := baseNow.Add(-90 * time.Minute)
		const dur5h = 5 * time.Hour
		const dur7d = 7 * 24 * time.Hour

		writeLamp := func(g5Rem float64, g5Reset time.Time, g5Obs time.Time) {
			st := map[string]any{
				"plans": map[string]any{authIdx: map[string]any{"plan": "Ultra", "checked": fakeNow.Unix()}},
				"groups": map[string]any{
					"antigravity:" + authIdx + ":antigravity:gemini-models": map[string]any{
						"last_seen": g5Obs.Unix(),
						"windows": map[string]any{
							"gemini-5h":     map[string]any{"remaining": g5Rem, "reset": g5Reset.Format(time.RFC3339), "last_seen": g5Obs.Unix()},
							"gemini-weekly": map[string]any{"remaining": 95.0, "reset": sharedStart.Add(dur7d).Format(time.RFC3339), "last_seen": g5Obs.Unix()},
						},
					},
					"antigravity:" + authIdx + ":antigravity:claude-and-gpt-models": map[string]any{
						"last_seen": g5Obs.Unix(),
						"windows": map[string]any{
							// Shares exact same cycle start as gemini_5h AND gemini_weekly!
							"3p-5h": map[string]any{"remaining": 90.0, "reset": sharedStart.Add(dur5h).Format(time.RFC3339), "last_seen": g5Obs.Unix()},
						},
					},
				},
			}
			b, _ := json.Marshal(st)
			if err := os.WriteFile(filepath.Join(tmpLamp, "state.json"), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		writeLamp(88.0, sharedStart.Add(dur5h), baseNow.Add(-2*time.Minute))

		var analyticsCalls atomic.Int32
		var reqFroms []int64
		var mu sync.Mutex
		var g5ResetToZero atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v0/management/auth-files":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"name": authFile, "provider": "antigravity", "auth_index": authIdx, "disabled": false},
					},
				})
			case "/v0/management/monitoring/account-history":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{
							"row_key": "ag-row-0", "matched": true,
							"total_requests": 100, "success_calls": 100,
							"total_tokens": 5_000_000, "total_cost": 10.0,
							"latest_request": map[string]any{"timestamp_ms": baseNow.Add(-60 * time.Second).UnixMilli(), "ok": true},
						},
					},
				})
			case "/v0/management/monitoring/account-window-usage":
				var req cpampWindowUsageReq
				_ = json.NewDecoder(r.Body).Decode(&req)
				items := make([]map[string]any, 0, len(req.Windows))
				for _, tgt := range req.Windows {
					if g5ResetToZero.Load() && tgt.WindowKey == "gemini_5h" {
						items = append(items, map[string]any{
							"request_key": tgt.RequestKey, "matched": true,
							"total_requests": 0, "total_tokens": 0, "total_cost": 0,
						})
						continue
					}
					items = append(items, map[string]any{
						"request_key": tgt.RequestKey, "matched": true,
						"total_requests": 20, "total_tokens": 1_000_000, "total_cost": 2.5,
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			case "/v0/management/model-prices":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"prices": map[string]any{
						"gemini-4-neon":     map[string]any{"prompt": 3.0, "cacheRead": 0.15},
						"claude-sonnet-4-6": map[string]any{"prompt": 3.0, "cacheRead": 0.30},
					},
				})
			case "/v0/management/monitoring/analytics":
				analyticsCalls.Add(1)
				var req cpampAnalyticsReq
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				reqFroms = append(reqFroms, req.FromMs)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"account_stats": []map[string]any{
						{
							"auth_provider_snapshot": "antigravity",
							"auth_indices":           []string{authIdx},
							"models": []map[string]any{
								{"model": "gemini-4-neon", "calls": 20, "success_calls": 20, "input_tokens": 1_000_000, "cache_read_tokens": 900_000, "total_tokens": 1_200_000, "cost": 2.5},
								{"model": "claude-sonnet-4-6", "calls": 8, "success_calls": 8, "input_tokens": 500_000, "cache_read_tokens": 400_000, "total_tokens": 600_000, "cost": 1.8},
							},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := NewCPACollector(CPAConfig{
			AuthsDir:         tmpAuths,
			LamplighterDir:   tmpLamp,
			ContainerAuthDir: "/root/.cli-proxy-api",
			CPAMPBaseURL:     srv.URL,
			AdminKeyEnv:      "test-admin-key",
		})
		c.nowFn = func() time.Time { return fakeNow }

		// 1. Initial collect: gemini_5h, claude_5h, gemini_weekly ALL share sharedStart!
		//    Must coalesce into EXACTLY 3 analytics requests (all + 24h + 1 shared cycle), NOT 5!
		pool1 := c.Collect(context.Background())
		if got := analyticsCalls.Load(); got != 3 {
			mu.Lock()
			fCopy := append([]int64(nil), reqFroms...)
			mu.Unlock()
			t.Fatalf("coalesced analyticsCalls = %d (froms=%v), want exactly 3 (all + 24h + 1 shared cycle)", got, fCopy)
		}
		// Single-account dedup: History.ModelUsage5h / 7d MUST be nil!
		if pool1.Accounts[0].History.ModelUsage5h != nil || pool1.Accounts[0].History.ModelUsage7d != nil {
			t.Fatalf("single-account dedup violated for 5h/7d: 5h=%+v 7d=%+v", pool1.Accounts[0].History.ModelUsage5h, pool1.Accounts[0].History.ModelUsage7d)
		}
		// 5h has both gemini-4-neon (20) and claude-sonnet-4-6 (8); 7d has ONLY gemini-4-neon (20)
		if len(pool1.Summary.ModelUsage5h) != 2 || len(pool1.Summary.ModelUsage7d) != 1 {
			t.Fatalf("unexpected coalesced 5h/7d lens: 5h=%+v 7d=%+v", pool1.Summary.ModelUsage5h, pool1.Summary.ModelUsage7d)
		}

		st1 := &BoardState{}
		st1.Set(Snapshot{GeneratedAtMs: fakeNow.UnixMilli(), RefreshIntervalSeconds: 15, Antigravity: pool1})
		etags1 := map[string]string{}
		for _, v := range []string{snapshotViewFull, snapshotViewSummary, snapshotViewCompact, snapshotViewTUI} {
			entry, _ := st1.GetView(v)
			etags1[v] = entry.etag
		}

		// 2. Idle 15s poll: 0 new analytics calls, semantic ETag MUST remain identical across all 4 views!
		fakeNow = fakeNow.Add(15 * time.Second)
		pool2 := c.Collect(context.Background())
		if got := analyticsCalls.Load(); got != 3 {
			t.Fatalf("idle poll must hit cache: analyticsCalls = %d, want 3", got)
		}
		st2 := &BoardState{}
		st2.Set(Snapshot{GeneratedAtMs: fakeNow.UnixMilli(), RefreshIntervalSeconds: 15, Antigravity: pool2})
		for _, v := range []string{snapshotViewFull, snapshotViewSummary, snapshotViewCompact, snapshotViewTUI} {
			entry, _ := st2.GetView(v)
			if entry.etag != etags1[v] {
				t.Fatalf("view=%s idle semantic ETag drifted: %q != %q", v, entry.etag, etags1[v])
			}
		}

		// 3. gemini_5h resets to 100% unopened dormant (even with NO new requests, only 5s later!):
		//    windowCyclesSig changes -> MUST invalidate immediately -> gemini-4-neon drops out of 5h, only claude-sonnet-4-6 remains!
		fakeNow = fakeNow.Add(5 * time.Second)
		g5ResetToZero.Store(true)
		writeLamp(100.0, fakeNow.Add(dur5h), fakeNow)
		pool3 := c.Collect(context.Background())
		if len(pool3.Summary.ModelUsage5h) != 1 || pool3.Summary.ModelUsage5h[0].Model != "claude-sonnet-4-6" {
			t.Fatalf("after gemini_5h reset to dormant, expected only claude-sonnet-4-6 in 5h, got %+v", pool3.Summary.ModelUsage5h)
		}
		st3 := &BoardState{}
		st3.Set(Snapshot{GeneratedAtMs: fakeNow.UnixMilli(), RefreshIntervalSeconds: 15, Antigravity: pool3})
		for _, v := range []string{snapshotViewFull, snapshotViewSummary, snapshotViewCompact, snapshotViewTUI} {
			entry, _ := st3.GetView(v)
			if entry.etag == etags1[v] {
				t.Fatalf("view=%s ETag must update after window cycle reset", v)
			}
		}
	})
}




