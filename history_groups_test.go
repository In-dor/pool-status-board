package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseHistoryGroupsValidationAndSanitizedErrors(t *testing.T) {
	const authDir = "/root/.cli-proxy-api"
	acctAFile := "antigravity-acct-a@example.invalid.json"
	acctBEmail := "acct-b@example.invalid"
	acctCIdx := "0123456789abcdef"

	t.Run("valid schema with string shorthand, object, 3 identifier kinds, RFC3339 & Unix sec", func(t *testing.T) {
		raw := `{
			"version": 1,
			"groups": [
				{
					"id": "ultra_family-1",
					"members": [
						"antigravity-acct-a@example.invalid.json",
						{ "account": "acct-b@example.invalid", "since": "2026-12-10T18:15:00Z" },
						{ "account": "0123456789ABCDEF", "since": 1796000000, "until": 1796500000 }
					]
				},
				{
					"id": "pro-pool-2",
					"scope": "cycle",
					"members": [
						{ "account": "antigravity-acct-d.json", "until": "2026-12-09T00:00:00+08:00" }
					]
				}
			]
		}`
		parsed, err := parseHistoryGroupsJSON([]byte(raw), authDir)
		if err != nil {
			t.Fatalf("parseHistoryGroupsJSON unexpected err: %v", err)
		}
		if len(parsed.Groups) != 2 {
			t.Fatalf("groups = %d, want 2", len(parsed.Groups))
		}
		g0 := parsed.Groups[0]
		if g0.ID != "ultra_family-1" || g0.Scope != historyGroupScopeAll || len(g0.Members) != 3 {
			t.Fatalf("unexpected g0: %+v", g0)
		}
		if g0.Members[0].kind != memberRefFileName || g0.Members[0].normValue != acctAFile {
			t.Fatalf("member[0] = %+v", g0.Members[0])
		}
		if g0.Members[1].kind != memberRefEmail || g0.Members[1].normValue != acctBEmail || g0.Members[1].sinceSec != time.Date(2026, 12, 10, 18, 15, 0, 0, time.UTC).Unix() {
			t.Fatalf("member[1] = %+v", g0.Members[1])
		}
		if g0.Members[2].kind != memberRefAuthIndex || g0.Members[2].normValue != acctCIdx || g0.Members[2].sinceSec != 1796000000 || g0.Members[2].untilSec != 1796500000 {
			t.Fatalf("member[2] = %+v", g0.Members[2])
		}
		g1 := parsed.Groups[1]
		if g1.ID != "pro-pool-2" || g1.Scope != historyGroupScopeCycle || g1.Members[0].untilSec <= 0 {
			t.Fatalf("unexpected g1: %+v", g1)
		}
	})

	secretEmail := "secret-user@private.invalid"
	secretFile := "antigravity-" + secretEmail + ".json"
	secretIdx := computeCPAAuthIndex("antigravity", authDir, secretFile)

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"malformed json", `{"version": 1, "groups": [`},
		{"bad version", `{"version": 2, "groups": []}`},
		{"invalid id uppercase", `{"version":1,"groups":[{"id":"BadUpper","members":["antigravity-a.json"]}]}`},
		{"invalid id contains email", fmt.Sprintf(`{"version":1,"groups":[{"id":%q,"members":["antigravity-a.json"]}]}`, secretEmail)},
		{"duplicate id", `{"version":1,"groups":[{"id":"g1","members":["antigravity-a.json"]},{"id":"g1","members":["antigravity-b.json"]}]}`},
		{"invalid scope", `{"version":1,"groups":[{"id":"g1","scope":"partial","members":["antigravity-a.json"]}]}`},
		{"empty members", `{"version":1,"groups":[{"id":"g1","members":[]}]}`},
		{"invalid account format", `{"version":1,"groups":[{"id":"g1","members":["not-valid-account"]}]}`},
		{"path traversal account", `{"version":1,"groups":[{"id":"g1","members":["../secret.json"]}]}`},
		{"bad since string", fmt.Sprintf(`{"version":1,"groups":[{"id":"g1","members":[{"account":%q,"since":"not-a-date"}]}]}`, secretFile)},
		{"float since", fmt.Sprintf(`{"version":1,"groups":[{"id":"g1","members":[{"account":%q,"since":1700000000.5}]}]}`, secretFile)},
		{"since >= until", fmt.Sprintf(`{"version":1,"groups":[{"id":"g1","members":[{"account":%q,"since":1700000100,"until":1700000100}]}]}`, secretFile)},
		{"duplicate member across groups by filename and email", fmt.Sprintf(`{"version":1,"groups":[{"id":"g1","members":[%q]},{"id":"g2","members":[%q]}]}`, secretFile, secretEmail)},
		{"duplicate member across groups by filename and auth_index", fmt.Sprintf(`{"version":1,"groups":[{"id":"g1","members":[%q]},{"id":"g2","members":[%q]}]}`, secretFile, secretIdx)},
		{"duplicate member within same group", fmt.Sprintf(`{"version":1,"groups":[{"id":"g1","members":[%q,%q]}]}`, secretFile, secretEmail)},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseHistoryGroupsJSON([]byte(tc.raw), authDir)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			errStr := err.Error()
			for _, sensitive := range []string{secretEmail, secretFile, secretIdx} {
				if strings.Contains(errStr, sensitive) {
					t.Fatalf("error string leaked sensitive value %q: %s", sensitive, errStr)
				}
			}
		})
	}
}

func TestHistoryGroupsHotReloadWatchAndFallback(t *testing.T) {
	tmpDir := t.TempDir()
	groupsPath := filepath.Join(tmpDir, "history_groups.json")
	c := NewCPACollector(CPAConfig{
		ContainerAuthDir:  "/root/.cli-proxy-api",
		HistoryGroupsFile: groupsPath,
	})

	// 1. Missing file: valid 0 groups, watcher sees false -> false
	if c.CheckHistoryGroupsChanged() {
		t.Fatalf("initial missing file should not report changed")
	}
	cfg0 := c.loadHistoryGroups()
	if len(cfg0.Groups) != 0 {
		t.Fatalf("missing file groups = %d, want 0", len(cfg0.Groups))
	}

	// 2. Create valid file -> watcher reports changed, loader parses 1 group
	valid1 := `{"version":1,"groups":[{"id":"ultra-1","members":["antigravity-acct-a.json","antigravity-acct-b.json"]}]}`
	if err := os.WriteFile(groupsPath, []byte(valid1), 0o600); err != nil {
		t.Fatal(err)
	}
	if !c.CheckHistoryGroupsChanged() {
		t.Fatalf("watcher should detect created history_groups.json")
	}
	if c.CheckHistoryGroupsChanged() {
		t.Fatalf("watcher should stay false when unchanged")
	}
	cfg1 := c.loadHistoryGroups()
	if len(cfg1.Groups) != 1 || cfg1.Groups[0].ID != "ultra-1" || len(cfg1.Groups[0].Members) != 2 {
		t.Fatalf("unexpected cfg1: %+v", cfg1)
	}

	// 3. Overwrite with malformed JSON containing sensitive string -> keep previous valid config & log sanitized error
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	broken := `{"version":1,"groups":[{"id":"bad@secret.invalid","members":["antigravity-secret@leak.invalid.json"]}]}`
	tFuture := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(groupsPath, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(groupsPath, tFuture, tFuture)

	if !c.CheckHistoryGroupsChanged() {
		t.Fatalf("watcher should detect updated history_groups.json")
	}
	cfgBroken := c.loadHistoryGroups()
	if len(cfgBroken.Groups) != 1 || cfgBroken.Groups[0].ID != "ultra-1" {
		t.Fatalf("broken config must retain last valid config, got: %+v", cfgBroken)
	}
	if strings.Contains(logBuf.String(), "secret@leak.invalid") || strings.Contains(logBuf.String(), "bad@secret.invalid") {
		t.Fatalf("log output leaked sensitive info: %s", logBuf.String())
	}

	// 4. Delete file -> watcher reports changed, loader returns 0 groups
	if err := os.Remove(groupsPath); err != nil {
		t.Fatal(err)
	}
	if !c.CheckHistoryGroupsChanged() {
		t.Fatalf("watcher should detect deleted history_groups.json")
	}
	cfgDeleted := c.loadHistoryGroups()
	if len(cfgDeleted.Groups) != 0 {
		t.Fatalf("deleted file should clear to 0 groups, got %d", len(cfgDeleted.Groups))
	}
}

func TestMergeTaggedHistoryPointsCrossMemberArbitration(t *testing.T) {
	const dur7d int64 = 7 * 86400
	base := int64(1796900000)
	reset1 := base + 3*86400
	reset2 := reset1 + dur7d

	t.Run("active beats historical within 60s overlap", func(t *testing.T) {
		pts := []taggedLampPoint{
			{pt: lampHistoryPoint{T: base, R: 20.0, X: reset1}, memberOrder: 0, active: false, priorityRank: 0},
			{pt: lampHistoryPoint{T: base + 30, R: 19.8, X: reset1}, memberOrder: 1, active: true, priorityRank: 1_000_001},
			{pt: lampHistoryPoint{T: base + 45, R: 20.1, X: reset1}, memberOrder: 0, active: false, priorityRank: 0},
		}
		out := mergeTaggedHistoryPoints(pts, dur7d)
		if len(out) != 1 || out[0].T != base+30 || out[0].R != 19.8 {
			t.Fatalf("expected active sample (T=%d, R=19.8), got %+v", base+30, out)
		}
	})

	t.Run("dual active same cycle chooses smaller R conservatively", func(t *testing.T) {
		pts := []taggedLampPoint{
			{pt: lampHistoryPoint{T: base, R: 50.2, X: reset1}, memberOrder: 0, active: true, priorityRank: 1_000_000},
			{pt: lampHistoryPoint{T: base + 25, R: 50.6, X: reset1}, memberOrder: 1, active: true, priorityRank: 1_000_001},
			{pt: lampHistoryPoint{T: base + 900, R: 49.5, X: reset1}, memberOrder: 0, active: true, priorityRank: 1_000_000},
			{pt: lampHistoryPoint{T: base + 920, R: 49.1, X: reset1}, memberOrder: 1, active: true, priorityRank: 1_000_001},
		}
		out := mergeTaggedHistoryPoints(pts, dur7d)
		if len(out) != 2 {
			t.Fatalf("expected 2 merged points, got %+v", out)
		}
		if out[0].R != 50.2 || out[1].R != 49.1 {
			t.Fatalf("expected conservative smaller R [50.2, 49.1], got %+v", out)
		}
	})

	t.Run("dual active preserves forward cycle reset and drops lagging old cycle", func(t *testing.T) {
		pts := []taggedLampPoint{
			{pt: lampHistoryPoint{T: reset1 - 20, R: 5.0, X: reset1}, memberOrder: 0, active: true, priorityRank: 1_000_000},
			{pt: lampHistoryPoint{T: reset1 + 15, R: 100.0, X: reset2}, memberOrder: 1, active: true, priorityRank: 1_000_001},
			{pt: lampHistoryPoint{T: reset1 + 30, R: 4.9, X: reset1}, memberOrder: 0, active: true, priorityRank: 1_000_000}, // lagging old cycle
		}
		out := mergeTaggedHistoryPoints(pts, dur7d)
		if len(out) != 2 || out[0].R != 5.0 || out[1].R != 100.0 || out[1].X != reset2 {
			t.Fatalf("unexpected reset arbitration: %+v", out)
		}
	})
}

func TestSharedHistoryFullPipelineHandoverAntiPollutionAndETag(t *testing.T) {
	tmpRoot := t.TempDir()
	authsDir := filepath.Join(tmpRoot, "auths")
	lampDir := filepath.Join(tmpRoot, "lamplighter")
	lampHistDir := filepath.Join(lampDir, "history")
	prioDir := filepath.Join(tmpRoot, "priority")
	groupsFile := filepath.Join(tmpRoot, "history_groups.json")

	for _, d := range []string{authsDir, lampHistDir, prioDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const containerDir = "/root/.cli-proxy-api"
	fileOldUltra := "antigravity-acct-a@example.invalid.json"
	fileNewUltra := "antigravity-acct-b@example.invalid.json"
	fileUnrelated := "antigravity-acct-c@example.invalid.json"
	fileDeletedUltra := "antigravity-acct-deleted@example.invalid.json"

	// Write auth files: acct-A disabled, acct-B active, acct-C unrelated disabled, acct-deleted NOT on disk
	if err := os.WriteFile(filepath.Join(authsDir, fileOldUltra), []byte(`{"type":"antigravity","disabled":true,"email":"acct-a@example.invalid","project_id":"proj-a-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authsDir, fileNewUltra), []byte(`{"type":"antigravity","disabled":false,"email":"acct-b@example.invalid","project_id":"proj-b-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authsDir, fileUnrelated), []byte(`{"type":"antigravity","disabled":true,"email":"acct-c@example.invalid","project_id":"proj-c-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	idxOld := computeCPAAuthIndex("antigravity", containerDir, fileOldUltra)
	idxNew := computeCPAAuthIndex("antigravity", containerDir, fileNewUltra)
	idxDel := computeCPAAuthIndex("antigravity", containerDir, fileDeletedUltra)

	// Timeline:
	// - Nov 10: acct-B ran as Pro (gemini-weekly=50%, argon=30%) -> MUST BE CUT OFF by since!
	// - Dec 08..Dec 10 18:15Z: acct-A ran as Ultra (gemini-weekly drops 60% -> 18%, reset=Dec 12 22:00Z)
	// - Dec 10 18:16Z: handover since boundary for acct-B
	// - Dec 11 01:45Z..02:00Z: acct-B takes over as Ultra (gemini-weekly 17.9% -> 17.0%, same reset=Dec 12 22:00Z)
	// - now: Dec 11 02:10Z
	handoverTime := time.Date(2026, 12, 10, 18, 16, 0, 0, time.UTC)
	nowTime := time.Date(2026, 12, 11, 2, 10, 0, 0, time.UTC)
	lastReqTime := nowTime.Add(-2 * time.Minute)
	reset7d := time.Date(2026, 12, 12, 22, 0, 0, 0, time.UTC)
	reset5h := nowTime.Add(3 * time.Hour)
	obsTime := time.Date(2026, 12, 11, 2, 0, 0, 0, time.UTC)

	// Write lamplighter state.json (acct-B is Ultra)
	lampState := map[string]any{
		"plans": map[string]any{
			idxOld: map[string]any{"plan": "g1-ultra-tier", "checked": handoverTime.Unix()},
			idxNew: map[string]any{"plan": "g1-ultra-tier", "checked": obsTime.Unix()},
		},
		"groups": map[string]any{
			"antigravity:" + idxNew + ":antigravity:gemini-models": map[string]any{
				"last_seen": obsTime.Unix(),
				"windows": map[string]any{
					"gemini-5h":     map[string]any{"remaining": 80.0, "reset": reset5h.Format(time.RFC3339), "last_seen": obsTime.Unix()},
					"gemini-weekly": map[string]any{"remaining": 17.0, "reset": reset7d.Format(time.RFC3339), "last_seen": obsTime.Unix()},
				},
			},
			// Stale Pro Argon residual in state.json for acct-B (must never leak on Ultra!)
			"antigravity:" + idxNew + ":antigravity:gemini-4-argon": map[string]any{
				"last_seen": obsTime.Unix(),
				"windows": map[string]any{
					"gemini-argon-wtu-weekly": map[string]any{"remaining": 20.0, "reset": reset7d.Format(time.RFC3339), "last_seen": obsTime.Unix()},
				},
			},
		},
	}
	lampStateBytes, _ := json.Marshal(lampState)
	if err := os.WriteFile(filepath.Join(lampDir, "state.json"), lampStateBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Write lamplighter history .jsonl files
	novT := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	dec10T1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	dec10T2 := time.Date(2026, 12, 10, 18, 15, 0, 0, time.UTC)
	dec11T1 := time.Date(2026, 12, 11, 1, 45, 0, 0, time.UTC)

	jsonlLines := []string{
		// Old November Pro samples on acct-B (MUST be filtered out by since AND Argon filter!)
		fmt.Sprintf(`{"k":"s","t":%d,"g":"antigravity:%s:antigravity:gemini-models","w":"gemini-weekly","r":55.0,"x":%d}`, novT.Unix(), idxNew, novT.Add(3*24*time.Hour).Unix()),
		fmt.Sprintf(`{"k":"s","t":%d,"g":"antigravity:%s:antigravity:gemini-4-argon","w":"gemini-argon-wtu-weekly","r":30.0,"x":%d}`, novT.Unix(), idxNew, novT.Add(3*24*time.Hour).Unix()),
		// Old deleted Ultra account sample on Dec 08
		fmt.Sprintf(`{"k":"s","t":%d,"g":"antigravity:%s:antigravity:gemini-models","w":"gemini-weekly","r":72.0,"x":%d}`, dec10T1.Add(-48*time.Hour).Unix(), idxDel, reset7d.Unix()),
		// acct-A Ultra samples up to Dec 10 18:15Z
		fmt.Sprintf(`{"k":"s","t":%d,"g":"antigravity:%s:antigravity:gemini-models","w":"gemini-weekly","r":25.0,"x":%d}`, dec10T1.Unix(), idxOld, reset7d.Unix()),
		fmt.Sprintf(`{"k":"s","t":%d,"g":"antigravity:%s:antigravity:gemini-models","w":"gemini-weekly","r":18.0,"x":%d}`, dec10T2.Unix(), idxOld, reset7d.Unix()),
		// acct-B Ultra takeover samples after since
		fmt.Sprintf(`{"k":"s","t":%d,"g":"antigravity:%s:antigravity:gemini-models","w":"gemini-weekly","r":17.9,"x":%d}`, dec11T1.Unix(), idxNew, reset7d.Unix()),
		fmt.Sprintf(`{"k":"s","t":%d,"g":"antigravity:%s:antigravity:gemini-models","w":"gemini-weekly","r":17.0,"x":%d}`, obsTime.Unix(), idxNew, reset7d.Unix()),
		// Even a post-since Argon residual must be filtered out because logical account tier is Ultra
		fmt.Sprintf(`{"k":"s","t":%d,"g":"antigravity:%s:antigravity:gemini-4-argon","w":"gemini-argon-wtu-weekly","r":15.0,"x":%d}`, obsTime.Unix(), idxNew, reset7d.Unix()),
	}
	if err := os.WriteFile(filepath.Join(lampHistDir, "2026-12-11.jsonl"), []byte(strings.Join(jsonlLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	writeGroups := func(scope string) {
		doc := map[string]any{
			"version": 1,
			"groups": []map[string]any{
				{
					"id":    "ultra-family-1",
					"scope": scope,
					"members": []any{
						fileDeletedUltra, // deleted from auths/, offline auth_index derived!
						map[string]any{"account": fileOldUltra},
						map[string]any{"account": fileNewUltra, "since": handoverTime.Format(time.RFC3339)},
					},
				},
			},
		}
		b, _ := json.Marshal(doc)
		if err := os.WriteFile(groupsFile, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeGroups("all")

	var mu sync.Mutex
	var sawAcctNewInAccountHistory bool
	var sawAcctNewInUnclippedAll bool
	var sawDeletedInWindowUsage bool
	var analyticsCallCount atomic.Int32
	var fbCallCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/management/auth-files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{
						"name":       fileOldUltra,
						"provider":   "antigravity",
						"auth_index": idxOld,
						"disabled":   true,
						"recent_requests": []map[string]any{
							{"time": "01:50-02:00", "success": 10, "failed": 1},
							{"time": "02:00-02:10", "success": 0, "failed": 0},
						},
					},
					{
						"name":       fileNewUltra,
						"provider":   "antigravity",
						"auth_index": idxNew,
						"disabled":   false,
						"recent_requests": []map[string]any{
							{"time": "01:50-02:00", "success": 5, "failed": 0},
							{"time": "02:00-02:10", "success": 15, "failed": 1},
						},
					},
				},
			})

		case "/v0/management/monitoring/account-history":
			var req cpampHistoryReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			items := make([]map[string]any, 0, len(req.Accounts))
			for _, a := range req.Accounts {
				if a.AuthIndex == idxNew {
					mu.Lock()
					sawAcctNewInAccountHistory = true
					mu.Unlock()
				}
				switch a.AuthIndex {
				case idxOld:
					items = append(items, map[string]any{
						"row_key":        a.RowKey,
						"matched":        true,
						"total_requests": 1000,
						"success_calls":  990,
						"failure_calls":  10,
						"total_tokens":   500_000_000,
						"total_cost":     1500.0,
						"latest_request": map[string]any{"timestamp_ms": dec10T2.UnixMilli(), "ok": true},
					})
				case idxDel:
					items = append(items, map[string]any{
						"row_key":        a.RowKey,
						"matched":        true,
						"total_requests": 200,
						"success_calls":  200,
						"failure_calls":  0,
						"total_tokens":   100_000_000,
						"total_cost":     300.0,
						"latest_request": map[string]any{"timestamp_ms": dec10T1.Add(-48 * time.Hour).UnixMilli(), "ok": true},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})

		case "/v0/management/monitoring/account-window-usage":
			var req cpampWindowUsageReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			items := make([]cpampWindowUsageItem, 0, len(req.Windows))
			for _, tgt := range req.Windows {
				isFB := strings.HasSuffix(tgt.RequestKey, "forecast_base")
				if isFB {
					fbCallCount.Add(1)
				}
				if tgt.AuthIndex == idxDel && tgt.AuthFileSnapshot == fileDeletedUltra {
					mu.Lock()
					sawDeletedInWindowUsage = true
					mu.Unlock()
				}
				// Verify acct-B never gets queried before handoverTime
				if tgt.AuthIndex == idxNew && tgt.FromMs < handoverTime.UnixMilli() {
					t.Errorf("acct-B window-usage queried before since: from=%d < since=%d (key=%s)", tgt.FromMs, handoverTime.UnixMilli(), tgt.RequestKey)
				}
				if tgt.WindowKey == "gemini_5h" && tgt.Period == "current" {
					if tgt.AuthIndex == idxNew {
						items = append(items, cpampWindowUsageItem{
							RequestKey: tgt.RequestKey, Matched: true, ScopeMatchStatus: "complete",
							TotalRequests: 5, TotalTokens: 2_000_000, TotalCost: 5.0, LastSeenMs: obsTime.UnixMilli(),
						})
					} else {
						items = append(items, cpampWindowUsageItem{
							RequestKey: tgt.RequestKey, Matched: true, ScopeMatchStatus: "complete",
							TotalRequests: 0, TotalTokens: 0, TotalCost: 0,
						})
					}
					continue
				}
				if tgt.WindowKey == "gemini_weekly" {
					switch tgt.Period {
					case "current":
						switch tgt.AuthIndex {
						case idxDel:
							items = append(items, cpampWindowUsageItem{
								RequestKey: tgt.RequestKey, Matched: true, ScopeMatchStatus: "complete",
								TotalRequests: 50, TotalTokens: 20_000_000, TotalCost: 100.0, LastSeenMs: dec10T1.Add(-48 * time.Hour).UnixMilli(),
							})
						case idxOld:
							// Same in cur and fb (old disabled account cancels out in cur - fb!)
							items = append(items, cpampWindowUsageItem{
								RequestKey: tgt.RequestKey, Matched: true, ScopeMatchStatus: "complete",
								TotalRequests: 900, TotalTokens: 450_000_000, TotalCost: 1490.0, LastSeenMs: dec10T2.UnixMilli(),
							})
						case idxNew:
							if isFB {
								items = append(items, cpampWindowUsageItem{
									RequestKey: tgt.RequestKey, Matched: true, ScopeMatchStatus: "complete",
									TotalRequests: 10, TotalTokens: 5_000_000, TotalCost: 15.0, LastSeenMs: obsTime.UnixMilli(),
								})
							} else {
								// Post-sample burn: +5 reqs, +$19.34 (+1.0% of ~$1933.73 full forecast)
								items = append(items, cpampWindowUsageItem{
									RequestKey: tgt.RequestKey, Matched: true, ScopeMatchStatus: "complete",
									TotalRequests: 15, TotalTokens: 7_000_000, TotalCost: 34.34, LastSeenMs: lastReqTime.UnixMilli(),
								})
							}
						}
					case "previous":
						// Only idxOld & idxDel intersect previous week; idxNew must NOT appear here
						if tgt.AuthIndex == idxOld {
							items = append(items, cpampWindowUsageItem{
								RequestKey: tgt.RequestKey, Matched: true, ScopeMatchStatus: "complete",
								TotalRequests: 850, TotalTokens: 420_000_000, TotalCost: 1534.0,
							})
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(cpampWindowUsageResp{Items: items})

		case "/v0/management/model-prices":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"prices": map[string]any{
					"gemini-4-neon":  map[string]any{"prompt": 3.0, "cacheRead": 0.15},
					"gemini-pro-old": map[string]any{"prompt": 2.0, "cacheRead": 0.2},
				},
			})

		case "/v0/management/monitoring/analytics":
			analyticsCallCount.Add(1)
			var req cpampAnalyticsReq
			_ = json.NewDecoder(r.Body).Decode(&req)

			if req.FromMs == 1 {
				for _, idx := range req.Filters.AuthIndices {
					if idx == idxNew {
						mu.Lock()
						sawAcctNewInUnclippedAll = true
						mu.Unlock()
					}
				}
				// Even if upstream mistakenly includes idxNew (old Nov Pro data) in FromMs=1 response,
				// strict per-range member matcher MUST reject idxNew from this response!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"account_stats": []map[string]any{
						{
							"auth_indices":      []string{idxOld},
							"calls":             1000,
							"success_calls":     990,
							"failure_calls":     10,
							"total_tokens":      500_000_000,
							"cost":              1500.0,
							"input_tokens":      10_000_000,
							"cache_read_tokens": 9_000_000,
							"last_seen_ms":      dec10T2.UnixMilli(),
							"models": []map[string]any{
								{"model": "gemini-4-neon", "calls": 1000, "success_calls": 990, "failure_calls": 10, "input_tokens": 10_000_000, "cache_read_tokens": 9_000_000, "total_tokens": 500_000_000, "cost": 1500.0},
							},
						},
						{
							"auth_indices":      []string{idxDel},
							"calls":             200,
							"success_calls":     200,
							"total_tokens":      100_000_000,
							"cost":              300.0,
							"input_tokens":      2_000_000,
							"cache_read_tokens": 1_800_000,
							"last_seen_ms":      dec10T1.Add(-48 * time.Hour).UnixMilli(),
							"models": []map[string]any{
								{"model": "gemini-4-neon", "calls": 200, "success_calls": 200, "input_tokens": 2_000_000, "cache_read_tokens": 1_800_000, "total_tokens": 100_000_000, "cost": 300.0},
							},
						},
						{
							// Poison November Pro data on idxNew that MUST be rejected from FromMs=1!
							"auth_indices":      []string{idxNew},
							"calls":             9999,
							"success_calls":     9999,
							"total_tokens":      999_000_000,
							"cost":              9999.0,
							"input_tokens":      99_000_000,
							"cache_read_tokens": 10_000_000,
							"models": []map[string]any{
								{"model": "gemini-pro-old", "calls": 9999, "success_calls": 9999, "input_tokens": 99_000_000, "cache_read_tokens": 10_000_000, "total_tokens": 999_000_000, "cost": 9999.0},
							},
						},
					},
				})
				return
			}

			// Clipped range starting at handoverTime (for idxNew)
			if req.FromMs == handoverTime.UnixMilli() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"account_stats": []map[string]any{
						{
							"auth_indices":      []string{idxNew},
							"calls":             25,
							"success_calls":     24,
							"failure_calls":     1,
							"total_tokens":      12_000_000,
							"cost":              34.34,
							"input_tokens":      1_000_000,
							"cache_read_tokens": 950_000,
							"last_seen_ms":      lastReqTime.UnixMilli(),
							"models": []map[string]any{
								{"model": "gemini-4-neon", "calls": 25, "success_calls": 24, "failure_calls": 1, "input_tokens": 1_000_000, "cache_read_tokens": 950_000, "total_tokens": 12_000_000, "cost": 34.34},
							},
						},
					},
				})
				return
			}

			// Other ranges (24h / 5h / 7d for idxOld/idxDel)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account_stats": []map[string]any{
					{
						"auth_indices":      []string{idxOld},
						"input_tokens":      3_000_000,
						"cache_read_tokens": 2_700_000,
						"last_seen_ms":      dec10T2.UnixMilli(),
						"models": []map[string]any{
							{"model": "gemini-4-neon", "calls": 120, "success_calls": 119, "failure_calls": 1, "input_tokens": 3_000_000, "cache_read_tokens": 2_700_000, "total_tokens": 60_000_000, "cost": 200.0},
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
		AuthsDir:          authsDir,
		PriorityDir:       prioDir,
		LamplighterDir:    lampDir,
		ContainerAuthDir:  containerDir,
		CPAMPBaseURL:      srv.URL,
		AdminKeyEnv:       "test-key",
		HistoryGroupsFile: groupsFile,
	})
	c.nowFn = func() time.Time { return nowTime }

	// --- Run 1: scope="all" ---
	poolAll := c.Collect(context.Background())
	if poolAll.Status != "online" || poolAll.Summary.ActiveAccounts != 1 || len(poolAll.Accounts) != 1 {
		t.Fatalf("unexpected poolAll: status=%s active=%d len=%d", poolAll.Status, poolAll.Summary.ActiveAccounts, len(poolAll.Accounts))
	}

	mu.Lock()
	if sawAcctNewInAccountHistory {
		t.Fatalf("anti-pollution violated: sliced member acct-B was sent to account-history!")
	}
	if sawAcctNewInUnclippedAll {
		t.Fatalf("anti-pollution violated: sliced member acct-B was sent in unclipped FromMs=1 analytics query!")
	}
	if !sawDeletedInWindowUsage {
		t.Fatalf("expected deleted member with offline auth_index + filename to be queried in account-window-usage")
	}
	mu.Unlock()

	acc := poolAll.Accounts[0]
	if acc.ID != "ag-ultra-1" || acc.Tier != "Ultra" {
		t.Fatalf("unexpected logical acc: id=%s tier=%s", acc.ID, acc.Tier)
	}
	if acc.SharedHistory == nil || acc.SharedHistory.ActiveMembers != 1 || acc.SharedHistory.HistoricalMembers != 2 || acc.SharedHistory.Scope != "all" {
		t.Fatalf("unexpected SharedHistory: %+v", acc.SharedHistory)
	}

	// Pipeline 4 (cumulative): idxDel(200, $300) + idxOld(1000, $1500) + sliced idxNew(25, $34.34) = 1225 reqs, $1834.34 (ZERO Nov Pro $9999!)
	if acc.History.TotalRequests != 1225 || math.Abs(acc.History.TotalCost-1834.34) > 1e-6 {
		t.Fatalf("scope=all cumulative history = (reqs=%d, cost=%.2f), want (1225, 1834.34)", acc.History.TotalRequests, acc.History.TotalCost)
	}
	// LatestRequestAtMs = max across members (acct-B lastReqTime)
	if acc.History.LatestRequestAtMs != lastReqTime.UnixMilli() {
		t.Fatalf("LatestRequestAtMs = %d, want %d", acc.History.LatestRequestAtMs, lastReqTime.UnixMilli())
	}

	// Pipeline 3 (recent_buckets): 01:50-02:00 = (10+5 ok, 1+0 fail), 02:00-02:10 = (0+15 ok, 0+1 fail) => 30 ok, 2 fail => 93.75%
	if !acc.History.HasRecentBuckets || acc.History.RecentWindowSuccess != 30 || acc.History.RecentWindowFailure != 2 {
		t.Fatalf("merged recent buckets = (has=%v ok=%d fail=%d), want (true, 30, 2)", acc.History.HasRecentBuckets, acc.History.RecentWindowSuccess, acc.History.RecentWindowFailure)
	}
	if acc.History.RecentWindowRate == nil || math.Abs(*acc.History.RecentWindowRate-93.75) > 1e-6 {
		t.Fatalf("merged recent rate = %v, want 93.75", acc.History.RecentWindowRate)
	}

	// Pipeline 2 (window usage & forecast):
	// gemini_weekly: current = 100 + 1490 + 34.34 = $1624.34; fb = 100 + 1490 + 15 = $1605.00;
	// usedPct = 83%, forecastCost = 1605 * (100/83) = $1933.73; postSampleCost = $19.34 (idxOld cancels out!) -> estRem = 17.0 - 1.0 = 16.0%
	var gem7d *AntigravityWindow
	for i := range acc.Windows {
		if acc.Windows[i].Key == "argon_weekly" {
			t.Fatalf("Ultra logical account must NEVER contain argon_weekly window")
		}
		if acc.Windows[i].Key == "gemini_weekly" {
			gem7d = &acc.Windows[i]
		}
	}
	if gem7d == nil {
		t.Fatalf("missing gemini_weekly window")
	}
	if math.Abs(gem7d.CurrentCost-1624.34) > 1e-6 {
		t.Fatalf("gemini_weekly CurrentCost = %.2f, want 1624.34", gem7d.CurrentCost)
	}
	if !gem7d.HasForecast || gem7d.ForecastBasis != "quota" || math.Abs(gem7d.ForecastCost-1933.73) > 0.05 {
		t.Fatalf("gemini_weekly Forecast = (%v, %s, %.2f), want (true, quota, ~1933.73)", gem7d.HasForecast, gem7d.ForecastBasis, gem7d.ForecastCost)
	}
	if math.Abs(gem7d.PostSampleCostUSD-19.34) > 0.01 || gem7d.PostSampleRequests != 5 {
		t.Fatalf("gemini_weekly PostSample = (cost=%.4f, reqs=%d), want (19.34, 5)", gem7d.PostSampleCostUSD, gem7d.PostSampleRequests)
	}
	if gem7d.EstimatedRemainingPercent == nil || math.Abs(*gem7d.EstimatedRemainingPercent-16.0) > 0.05 {
		t.Fatalf("gemini_weekly EstimatedRemainingPercent = %v, want ~16.0", gem7d.EstimatedRemainingPercent)
	}

	// Pipeline 5 (cache & models): NO gemini-pro-old leakage! All-time cache = (9M+1.8M+0.95M) / (10M+2M+1M) = 11.75M / 13M = 90.38%
	for _, m := range poolAll.Summary.ModelUsage {
		if m.Model == "gemini-pro-old" {
			t.Fatalf("old Pro model leaked into summary.model_usage: %+v", m)
		}
	}
	if len(poolAll.Summary.ModelUsage) != 1 || poolAll.Summary.ModelUsage[0].Requests != 1225 {
		t.Fatalf("unexpected summary.model_usage: %+v", poolAll.Summary.ModelUsage)
	}
	if poolAll.Summary.WeightedCacheHitRate == nil || math.Abs(*poolAll.Summary.WeightedCacheHitRate-90.38) > 0.02 {
		t.Fatalf("WeightedCacheHitRate = %v, want ~90.38", poolAll.Summary.WeightedCacheHitRate)
	}
	// Single logical account dedup: account-level history.model_usage* must stay nil
	if len(acc.History.ModelUsage) != 0 {
		t.Fatalf("single logical account must deduplicate history.model_usage")
	}

	// Pipeline 1 (.jsonl history): 30d curve has idxDel (Dec 08) + idxOld (Dec 10) + idxNew (Dec 11),
	// ZERO Nov Pro points, ZERO Argon series, ZERO false cycle resets!
	hist30d, ok := c.GetAccountHistory("ag-ultra-1", "7d", "30d")
	if !ok {
		t.Fatalf("GetAccountHistory failed")
	}
	for _, s := range hist30d.Series {
		if s.Key == "argon_weekly" || s.Group == "argon" {
			t.Fatalf("Argon series leaked into Ultra history: %+v", s)
		}
		if s.Key == "gemini_weekly" {
			if len(s.CycleResets) != 0 {
				t.Fatalf("unexpected false cycle reset across handover: %+v", s.CycleResets)
			}
			for _, pt := range s.Points {
				if int64(pt[0]) < dec10T1.Add(-72*time.Hour).Unix() {
					t.Fatalf("pre-since November point leaked into 30d history: %v", pt)
				}
			}
			if len(s.Points) < 4 {
				t.Fatalf("expected merged handover points >= 4, got %+v", s.Points)
			}
		}
	}

	// Verify strict zero sensitive info leakage in public JSON DTO
	pubJSON, _ := json.Marshal(poolAll)
	for _, forbidden := range []string{
		"ultra-family-1", "acct-a@example.invalid", "acct-b@example.invalid", "acct-c@example.invalid",
		fileOldUltra, fileNewUltra, fileDeletedUltra, idxOld, idxNew, idxDel, "proj-a-secret", "proj-b-secret",
	} {
		if bytes.Contains(pubJSON, []byte(forbidden)) {
			t.Fatalf("public DTO leaked sensitive token %q", forbidden)
		}
	}

	// --- Run 2: Idle 15s poll with unchanged config -> 0 new fb/analytics calls (only 1 sliced enrichHistory call) & identical ETag ---
	state := &BoardState{}
	state.Set(Snapshot{GeneratedAtMs: nowTime.UnixMilli(), RefreshIntervalSeconds: 15, Antigravity: poolAll})
	v1, _ := state.GetView(snapshotViewFull)

	fbBeforeIdle := fbCallCount.Load()
	analyticsBeforeIdle := analyticsCallCount.Load()

	nowTime = nowTime.Add(15 * time.Second)
	poolIdle := c.Collect(context.Background())
	state.Set(Snapshot{GeneratedAtMs: nowTime.UnixMilli(), RefreshIntervalSeconds: 15, Antigravity: poolIdle})
	v2, _ := state.GetView(snapshotViewFull)

	if fbCallCount.Load() != fbBeforeIdle {
		t.Fatalf("idle poll missed fbCache: before=%d after=%d", fbBeforeIdle, fbCallCount.Load())
	}
	// enrichHistory issues 1 clipped analytics query for acct-B; enrichCacheAnalytics hits cache (0 queries!)
	if analyticsCallCount.Load()-analyticsBeforeIdle != 1 {
		t.Fatalf("expected exactly 1 analytics call on idle poll (from sliced enrichHistory, 0 from cache analytics), got +%d", analyticsCallCount.Load()-analyticsBeforeIdle)
	}
	if v2.etag != v1.etag {
		t.Fatalf("idle poll semantic ETag drifted: %q != %q", v2.etag, v1.etag)
	}

	// --- Run 3: Hot-reload scope="cycle" -> invalidates analyticsCache & fbCache, changes ETag, cumulative/24h only active! ---
	writeGroups("cycle")
	tLater := time.Now().Add(4 * time.Second)
	_ = os.Chtimes(groupsFile, tLater, tLater)
	nowTime = nowTime.Add(15 * time.Second)

	poolCycle := c.Collect(context.Background())
	state.Set(Snapshot{GeneratedAtMs: nowTime.UnixMilli(), RefreshIntervalSeconds: 15, Antigravity: poolCycle})
	v3, _ := state.GetView(snapshotViewFull)

	if v3.etag == v2.etag {
		t.Fatalf("hot-reloading history_groups.json scope must change semantic ETag")
	}
	if fbCallCount.Load() <= fbBeforeIdle {
		t.Fatalf("hot-reloading history_groups.json must invalidate fbCache via groupsSig")
	}
	accCycle := poolCycle.Accounts[0]
	if accCycle.SharedHistory == nil || accCycle.SharedHistory.Scope != "cycle" {
		t.Fatalf("expected scope=cycle, got %+v", accCycle.SharedHistory)
	}
	// In scope="cycle": cumulative history MUST ONLY count active member (sliced acct-B: 25 reqs, $34.34)
	if accCycle.History.TotalRequests != 25 || math.Abs(accCycle.History.TotalCost-34.34) > 1e-6 {
		t.Fatalf("scope=cycle cumulative history = (reqs=%d, cost=%.2f), want active-only (25, 34.34)", accCycle.History.TotalRequests, accCycle.History.TotalCost)
	}
	// In scope="cycle": all/24h model_usage only counts active member (25 reqs), while 7d still merges group (120+25=145 reqs)!
	if len(poolCycle.Summary.ModelUsage) != 1 || poolCycle.Summary.ModelUsage[0].Requests != 25 {
		t.Fatalf("scope=cycle summary.model_usage = %+v, want active-only 25 reqs", poolCycle.Summary.ModelUsage)
	}
	if len(poolCycle.Summary.ModelUsage7d) != 1 || poolCycle.Summary.ModelUsage7d[0].Requests != 145 {
		t.Fatalf("scope=cycle summary.model_usage_7d = %+v, want merged group 145 reqs", poolCycle.Summary.ModelUsage7d)
	}
	// Window usage (7d) STILL merges group members in scope="cycle"
	var gem7dCycle *AntigravityWindow
	for i := range accCycle.Windows {
		if accCycle.Windows[i].Key == "gemini_weekly" {
			gem7dCycle = &accCycle.Windows[i]
		}
	}
	if gem7dCycle == nil || math.Abs(gem7dCycle.CurrentCost-1624.34) > 1e-6 {
		t.Fatalf("scope=cycle gemini_weekly CurrentCost = %+v, want 1624.34", gem7dCycle)
	}
}

func TestMultiActiveMemberGroupLiveSelectionAndStableSort(t *testing.T) {
	tmpRoot := t.TempDir()
	authsDir := filepath.Join(tmpRoot, "auths")
	lampDir := filepath.Join(tmpRoot, "lamplighter")
	prioDir := filepath.Join(tmpRoot, "priority")
	groupsFile := filepath.Join(tmpRoot, "history_groups.json")
	for _, d := range []string{authsDir, lampDir, prioDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const containerDir = "/root/.cli-proxy-api"
	fileA := "antigravity-dual-a.json"
	fileB := "antigravity-dual-b.json"
	fileSolo := "antigravity-solo-z.json"
	fileInactive := "antigravity-inactive-only.json"

	for _, f := range []struct {
		name     string
		disabled bool
	}{
		{fileA, false},
		{fileB, false},
		{fileSolo, false},
		{fileInactive, true},
	} {
		content := fmt.Sprintf(`{"type":"antigravity","disabled":%v,"email":"%s@example.invalid"}`, f.disabled, strings.TrimSuffix(f.name, ".json"))
		if err := os.WriteFile(filepath.Join(authsDir, f.name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	idxA := computeCPAAuthIndex("antigravity", containerDir, fileA)
	idxB := computeCPAAuthIndex("antigravity", containerDir, fileB)
	idxSolo := computeCPAAuthIndex("antigravity", containerDir, fileSolo)

	nowTime := time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC)
	resetFuture := nowTime.Add(4 * time.Hour)
	resetPast := nowTime.Add(-10 * time.Minute)

	// Member A has stale gemini_5h and older gemini_weekly; Member B has fresh gemini_5h (non-stale) and newer non-priority gemini_weekly.
	lampState := map[string]any{
		"plans": map[string]any{
			idxA:    map[string]any{"plan": "g1-ultra-tier"},
			idxB:    map[string]any{"plan": "g1-ultra-tier"},
			idxSolo: map[string]any{"plan": "g1-ultra-tier"},
		},
		"groups": map[string]any{
			"antigravity:" + idxA + ":antigravity:gemini-models": map[string]any{
				"last_seen": nowTime.Add(-20 * time.Minute).Unix(),
				"windows": map[string]any{
					"gemini-5h":     map[string]any{"remaining": 40.0, "reset": resetPast.Format(time.RFC3339), "last_seen": nowTime.Add(-15 * time.Minute).Unix()},
					"gemini-weekly": map[string]any{"remaining": 62.5, "reset": resetFuture.Format(time.RFC3339), "last_seen": nowTime.Add(-20 * time.Minute).Unix()},
				},
			},
			"antigravity:" + idxB + ":antigravity:gemini-models": map[string]any{
				"last_seen": nowTime.Add(-2 * time.Minute).Unix(),
				"windows": map[string]any{
					"gemini-5h":     map[string]any{"remaining": 88.25, "reset": resetFuture.Format(time.RFC3339), "last_seen": nowTime.Add(-2 * time.Minute).Unix()},
					"gemini-weekly": map[string]any{"remaining": 61.75, "reset": resetFuture.Format(time.RFC3339), "last_seen": nowTime.Add(-2 * time.Minute).Unix()},
				},
			},
			"antigravity:" + idxSolo + ":antigravity:gemini-models": map[string]any{
				"last_seen": nowTime.Add(-5 * time.Minute).Unix(),
				"windows": map[string]any{
					"gemini-5h": map[string]any{"remaining": 95.0, "reset": resetFuture.Format(time.RFC3339), "last_seen": nowTime.Add(-5 * time.Minute).Unix()},
				},
			},
		},
	}
	lsb, _ := json.Marshal(lampState)
	if err := os.WriteFile(filepath.Join(lampDir, "state.json"), lsb, 0o600); err != nil {
		t.Fatal(err)
	}

	// Group "z-dual-pool" has 2 active members; group "dead-group" has 0 active members (must NOT be emitted!)
	groupsJSON := fmt.Sprintf(`{
		"version": 1,
		"groups": [
			{"id": "z-dual-pool", "scope": "all", "members": [%q, %q]},
			{"id": "dead-group", "scope": "all", "members": [%q]}
		]
	}`, fileA, fileB, fileInactive)
	if err := os.WriteFile(groupsFile, []byte(groupsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	c := NewCPACollector(CPAConfig{
		AuthsDir:          authsDir,
		PriorityDir:       prioDir,
		LamplighterDir:    lampDir,
		ContainerAuthDir:  containerDir,
		HistoryGroupsFile: groupsFile,
	})
	c.nowFn = func() time.Time { return nowTime }

	pool := c.Collect(context.Background())
	// Expected: 2 Ultra logical accounts: "acct:<hash>" sorts before "group:z-dual-pool", dead-group omitted!
	if pool.Summary.ActiveAccounts != 2 || len(pool.Accounts) != 2 {
		t.Fatalf("ActiveAccounts = %d (len=%d), want 2", pool.Summary.ActiveAccounts, len(pool.Accounts))
	}
	soloAcc := pool.Accounts[0]
	dualAcc := pool.Accounts[1]
	if soloAcc.SharedHistory != nil {
		t.Fatalf("standalone account must have nil SharedHistory, got %+v", soloAcc.SharedHistory)
	}
	if dualAcc.SharedHistory == nil || dualAcc.SharedHistory.ActiveMembers != 2 || dualAcc.SharedHistory.HistoricalMembers != 0 || dualAcc.SharedHistory.Scope != "all" {
		t.Fatalf("dualAcc SharedHistory = %+v, want {2, 0, all}", dualAcc.SharedHistory)
	}

	// Live windows of dualAcc must pick Member B (non-stale 88.25 for 5h, newer 61.75 for weekly)
	winMap := map[string]AntigravityWindow{}
	for _, w := range dualAcc.Windows {
		winMap[w.Key] = w
	}
	if winMap["gemini_5h"].RemainingPercent != 88.25 || winMap["gemini_5h"].Stale {
		t.Fatalf("dualAcc gemini_5h = %+v, want 88.25 non-stale", winMap["gemini_5h"])
	}
	if winMap["gemini_weekly"].RemainingPercent != 61.75 {
		t.Fatalf("dualAcc gemini_weekly = %+v, want 61.75 (newer observed)", winMap["gemini_weekly"])
	}

	// Disable Member A in group -> dualAcc stays at index 1 ("group:z-dual-pool" stable sort key!)
	if err := os.WriteFile(filepath.Join(authsDir, fileA), []byte(`{"type":"antigravity","disabled":true,"email":"antigravity-dual-a@example.invalid"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	poolAfterSwap := c.Collect(context.Background())
	if len(poolAfterSwap.Accounts) != 2 || poolAfterSwap.Accounts[1].ID != dualAcc.ID {
		t.Fatalf("expected stable public ID %s after member swap, got %+v", dualAcc.ID, poolAfterSwap.Accounts)
	}
	if sh := poolAfterSwap.Accounts[1].SharedHistory; sh == nil || sh.ActiveMembers != 1 || sh.HistoricalMembers != 1 {
		t.Fatalf("expected {1 active, 1 historical} after disabling member A, got %+v", sh)
	}
}

func TestDeletedEmailAndHexMemberResolutionAndPriorityFallbackPrecedence(t *testing.T) {
	tmpRoot := t.TempDir()
	authsDir := filepath.Join(tmpRoot, "auths")
	lampDir := filepath.Join(tmpRoot, "lamplighter")
	prioDir := filepath.Join(tmpRoot, "priority")
	groupsFile := filepath.Join(tmpRoot, "history_groups.json")
	for _, d := range []string{authsDir, lampDir, prioDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const containerDir = "/root/.cli-proxy-api"
	activeFile1 := "antigravity-live-1.json"
	activeFile2 := "antigravity-live-2.json"
	if err := os.WriteFile(filepath.Join(authsDir, activeFile1), []byte(`{"type":"antigravity","disabled":false,"email":"live1@example.invalid"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authsDir, activeFile2), []byte(`{"type":"antigravity","disabled":false,"email":"live2@example.invalid"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	idxLive1 := computeCPAAuthIndex("antigravity", containerDir, activeFile1)
	idxLive2 := computeCPAAuthIndex("antigravity", containerDir, activeFile2)
	deletedEmail := "gone@example.invalid"
	expectedDelEmailFile := "antigravity-" + deletedEmail + ".json"
	expectedDelEmailIdx := computeCPAAuthIndex("antigravity", containerDir, expectedDelEmailFile)
	deletedHexIdx := "deadbeef01234567"

	nowTime := time.Date(2026, 12, 11, 5, 0, 0, 0, time.UTC)
	resetFuture := nowTime.Add(3 * time.Hour)

	// live1 has high-precision lamplighter data (older obs); live2 has ONLY priority fallback (newer obs) -> live1 MUST win!
	lampState := map[string]any{
		"plans": map[string]any{
			idxLive1: map[string]any{"plan": "g1-ultra-tier"},
			idxLive2: map[string]any{"plan": "g1-ultra-tier"},
		},
		"groups": map[string]any{
			"antigravity:" + idxLive1 + ":antigravity:gemini-models": map[string]any{
				"last_seen": nowTime.Add(-10 * time.Minute).Unix(),
				"windows": map[string]any{
					"gemini-5h": map[string]any{"remaining": 73.456, "reset": resetFuture.Format(time.RFC3339), "last_seen": nowTime.Add(-10 * time.Minute).Unix()},
				},
			},
		},
	}
	prioState := map[string]any{
		"entries": map[string]any{
			idxLive2 + "|model_group=gemini": map[string]any{
				"provider":               "antigravity",
				"model_group":            "gemini",
				"auth_index":             idxLive2,
				"observed_at":            nowTime.Add(-1 * time.Minute).Format(time.RFC3339),
				"short_window_reset_at":  resetFuture.Format(time.RFC3339),
				"short_window_remaining": 73.0,
				"plan_type":              "ultra",
			},
		},
	}
	lsb, _ := json.Marshal(lampState)
	psb, _ := json.Marshal(prioState)
	_ = os.WriteFile(filepath.Join(lampDir, "state.json"), lsb, 0o600)
	_ = os.WriteFile(filepath.Join(prioDir, "state.json"), psb, 0o600)

	groupsJSON := fmt.Sprintf(`{
		"version": 1,
		"groups": [
			{
				"id": "offline-test",
				"scope": "all",
				"members": [%q, %q, %q, %q]
			}
		]
	}`, deletedEmail, deletedHexIdx, activeFile1, activeFile2)
	if err := os.WriteFile(groupsFile, []byte(groupsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var sawEmailDerivedInWinUsage bool
	var sawHexOnlyInWinUsage bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/management/auth-files":
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
		case "/v0/management/monitoring/account-history":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		case "/v0/management/monitoring/account-window-usage":
			var req cpampWindowUsageReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, tgt := range req.Windows {
				if tgt.AuthIndex == expectedDelEmailIdx && tgt.AuthFileSnapshot == expectedDelEmailFile {
					sawEmailDerivedInWinUsage = true
				}
				if tgt.AuthIndex == deletedHexIdx {
					sawHexOnlyInWinUsage = true
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		case "/v0/management/model-prices":
			_ = json.NewEncoder(w).Encode(map[string]any{"prices": map[string]any{}})
		case "/v0/management/monitoring/analytics":
			_ = json.NewEncoder(w).Encode(map[string]any{"account_stats": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewCPACollector(CPAConfig{
		AuthsDir:          authsDir,
		PriorityDir:       prioDir,
		LamplighterDir:    lampDir,
		ContainerAuthDir:  containerDir,
		CPAMPBaseURL:      srv.URL,
		AdminKeyEnv:       "test-key",
		HistoryGroupsFile: groupsFile,
	})
	c.nowFn = func() time.Time { return nowTime }

	pool := c.Collect(context.Background())
	if len(pool.Accounts) != 1 {
		t.Fatalf("expected 1 logical account, got %d", len(pool.Accounts))
	}
	acc := pool.Accounts[0]
	if acc.SharedHistory == nil || acc.SharedHistory.ActiveMembers != 2 || acc.SharedHistory.HistoricalMembers != 2 {
		t.Fatalf("unexpected SharedHistory: %+v", acc.SharedHistory)
	}
	if len(acc.Windows) != 1 || acc.Windows[0].RemainingPercent != 73.456 {
		t.Fatalf("non-priority lamplighter window 73.456 must beat newer priority fallback 73.0, got %+v", acc.Windows)
	}
	if !sawEmailDerivedInWinUsage {
		t.Fatalf("expected deleted email member to derive offline filename + auth_index for window-usage")
	}
	if sawHexOnlyInWinUsage {
		t.Fatalf("deleted hex-only member without filename must be skipped in window-usage")
	}

	// Verify resolved cross-group conflict falls back to previous valid resolved config!
	customFile := "custom-alias.json"
	if err := os.WriteFile(filepath.Join(authsDir, customFile), []byte(`{"type":"antigravity","disabled":false,"email":"alias@example.invalid"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	conflictJSON := fmt.Sprintf(`{
		"version": 1,
		"groups": [
			{"id": "g-one", "members": [%q]},
			{"id": "g-two", "members": ["alias@example.invalid"]}
		]
	}`, customFile)
	tLater := time.Now().Add(5 * time.Second)
	if err := os.WriteFile(groupsFile, []byte(conflictJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(groupsFile, tLater, tLater)

	poolFallback := c.Collect(context.Background())
	// Must retain previous "offline-test" group (2 active grouped) + 1 standalone customFile = 2 logical accounts, NOT split live1/live2!
	if len(poolFallback.Accounts) != 2 {
		t.Fatalf("resolved cross-group conflict must retain last valid resolved group, got %d accounts: %+v", len(poolFallback.Accounts), poolFallback.Accounts)
	}
}
