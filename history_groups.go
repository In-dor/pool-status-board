package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	historyGroupScopeAll   = "all"
	historyGroupScopeCycle = "cycle"
)

var historyGroupIDRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

type memberRefKind int

const (
	memberRefFileName memberRefKind = iota + 1
	memberRefEmail
	memberRefAuthIndex
)

type historyGroupsFileRaw struct {
	Version int                  `json:"version"`
	Groups  []historyGroupRawDef `json:"groups"`
}

type historyGroupRawDef struct {
	ID      string                  `json:"id"`
	Scope   string                  `json:"scope"`
	Members []historyMemberRawEntry `json:"members"`
}

type historyMemberRawEntry struct {
	Account string
	Since   json.RawMessage
	Until   json.RawMessage
}

func (e *historyMemberRawEntry) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("empty member entry")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return errors.New("invalid member string")
		}
		e.Account = s
		return nil
	}
	if trimmed[0] == '{' {
		var obj struct {
			Account string          `json:"account"`
			Since   json.RawMessage `json:"since"`
			Until   json.RawMessage `json:"until"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return errors.New("invalid member object")
		}
		e.Account = obj.Account
		e.Since = obj.Since
		e.Until = obj.Until
		return nil
	}
	return errors.New("member must be string or object")
}

type historyGroupMemberDef struct {
	rawAccount   string
	kind         memberRefKind
	normValue    string // lowercase auth_index, exact fileName, or lowercase email
	canonicalIdx string // offline auth_index for syntactic duplicate checks
	sinceSec     int64
	untilSec     int64
}

type historyGroupDef struct {
	ID      string
	Scope   string
	Members []historyGroupMemberDef
}

type parsedHistoryGroups struct {
	Groups []historyGroupDef
}

type rawLoadedAuth struct {
	fileName  string
	provider  string
	email     string
	label     string
	projectID string
	authIndex string
	disabled  bool
}

type internalCPAMember struct {
	fileName            string
	provider            string
	email               string
	label               string
	projectID           string
	authIndex           string
	active              bool
	configOrder         int
	sinceSec            int64
	untilSec            int64
	hasRecentBuckets    bool
	recentBuckets       []AntigravityRecentBucket
	recentWindowSuccess int64
	recentWindowFailure int64
}

func (m internalCPAMember) hasTimeSlice() bool {
	return m.sinceSec > 0 || m.untilSec > 0
}

func isHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func classifyMemberAccount(raw, containerAuthDir string) (memberRefKind, string, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, "", "", errors.New("empty member account")
	}
	if strings.ContainsAny(s, "/\\\x00") || strings.Contains(s, "..") {
		return 0, "", "", errors.New("invalid member account path")
	}
	if isHex16(s) {
		lower := strings.ToLower(s)
		return memberRefAuthIndex, lower, lower, nil
	}
	lower := strings.ToLower(s)
	if strings.HasSuffix(lower, ".json") {
		if len(s) <= 5 {
			return 0, "", "", errors.New("invalid member filename")
		}
		idx := computeCPAAuthIndex("antigravity", containerAuthDir, s)
		return memberRefFileName, s, idx, nil
	}
	if at := strings.IndexByte(s, '@'); at > 0 && at < len(s)-1 && !strings.ContainsAny(s, " \t\r\n") {
		derivedFile := "antigravity-" + s + ".json"
		idx := computeCPAAuthIndex("antigravity", containerAuthDir, derivedFile)
		return memberRefEmail, lower, idx, nil
	}
	return 0, "", "", errors.New("unsupported member account format")
}

func parseFlexUnixSec(raw json.RawMessage) (int64, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return 0, false, errors.New("invalid timestamp string")
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, false, nil
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			sec := t.Unix()
			if sec <= 0 {
				return 0, false, errors.New("timestamp must be positive")
			}
			return sec, true, nil
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			sec := t.Unix()
			if sec <= 0 {
				return 0, false, errors.New("timestamp must be positive")
			}
			return sec, true, nil
		}
		return 0, false, errors.New("invalid RFC3339 timestamp")
	}
	// Must be positive integer Unix seconds
	if (trimmed[0] >= '0' && trimmed[0] <= '9') || trimmed[0] == '-' {
		numStr := string(trimmed)
		if strings.ContainsAny(numStr, ".eE") {
			return 0, false, errors.New("unix timestamp must be an integer")
		}
		sec, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || sec <= 0 {
			return 0, false, errors.New("unix timestamp must be a positive integer")
		}
		return sec, true, nil
	}
	return 0, false, errors.New("invalid timestamp value")
}

// parseHistoryGroupsJSON parses and strictly validates history_groups.json.
// Returned errors are strictly sanitized and NEVER contain real emails, filenames,
// auth_index values, or unvalidated group IDs.
func parseHistoryGroupsJSON(raw []byte, containerAuthDir string) (*parsedHistoryGroups, error) {
	var doc historyGroupsFileRaw
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("malformed JSON syntax or schema")
	}
	if doc.Version != 1 {
		return nil, fmt.Errorf("unsupported schema version %d", doc.Version)
	}

	seenGroupIDs := make(map[string]struct{}, len(doc.Groups))
	seenGlobalCanonical := map[string]string{} // canonical key -> group index label
	seenGlobalEmail := map[string]string{}

	out := &parsedHistoryGroups{
		Groups: make([]historyGroupDef, 0, len(doc.Groups)),
	}

	for gi, g := range doc.Groups {
		id := strings.TrimSpace(g.ID)
		if !historyGroupIDRegexp.MatchString(id) {
			return nil, fmt.Errorf("group[%d] has invalid id", gi)
		}
		if _, dup := seenGroupIDs[id]; dup {
			return nil, fmt.Errorf("duplicate group id %q", id)
		}
		seenGroupIDs[id] = struct{}{}

		scope := strings.ToLower(strings.TrimSpace(g.Scope))
		if scope == "" {
			scope = historyGroupScopeAll
		}
		if scope != historyGroupScopeAll && scope != historyGroupScopeCycle {
			return nil, fmt.Errorf("group %q has invalid scope", id)
		}
		if len(g.Members) == 0 {
			return nil, fmt.Errorf("group %q has empty members", id)
		}

		members := make([]historyGroupMemberDef, 0, len(g.Members))
		seenInGroupCanonical := map[string]struct{}{}
		seenInGroupEmail := map[string]struct{}{}

		for mi, m := range g.Members {
			kind, normVal, canonIdx, err := classifyMemberAccount(m.Account, containerAuthDir)
			if err != nil {
				return nil, fmt.Errorf("group %q member[%d]: %s", id, mi, err.Error())
			}
			sinceSec, hasSince, err := parseFlexUnixSec(m.Since)
			if err != nil {
				return nil, fmt.Errorf("group %q member[%d] since: %s", id, mi, err.Error())
			}
			untilSec, hasUntil, err := parseFlexUnixSec(m.Until)
			if err != nil {
				return nil, fmt.Errorf("group %q member[%d] until: %s", id, mi, err.Error())
			}
			if hasSince && hasUntil && sinceSec >= untilSec {
				return nil, fmt.Errorf("group %q member[%d]: since >= until", id, mi)
			}

			if canonIdx != "" {
				if _, dup := seenInGroupCanonical[canonIdx]; dup {
					return nil, fmt.Errorf("group %q contains duplicate member", id)
				}
				if prevGroup, dup := seenGlobalCanonical[canonIdx]; dup {
					return nil, fmt.Errorf("member belongs to multiple groups (%s and %s)", prevGroup, id)
				}
				seenInGroupCanonical[canonIdx] = struct{}{}
				seenGlobalCanonical[canonIdx] = id
			}
			if kind == memberRefEmail {
				if _, dup := seenInGroupEmail[normVal]; dup {
					return nil, fmt.Errorf("group %q contains duplicate member", id)
				}
				if prevGroup, dup := seenGlobalEmail[normVal]; dup {
					return nil, fmt.Errorf("member belongs to multiple groups (%s and %s)", prevGroup, id)
				}
				seenInGroupEmail[normVal] = struct{}{}
				seenGlobalEmail[normVal] = id
			}

			members = append(members, historyGroupMemberDef{
				rawAccount:   strings.TrimSpace(m.Account),
				kind:         kind,
				normValue:    normVal,
				canonicalIdx: canonIdx,
				sinceSec:     sinceSec,
				untilSec:     untilSec,
			})
		}

		out.Groups = append(out.Groups, historyGroupDef{
			ID:      id,
			Scope:   scope,
			Members: members,
		})
	}
	return out, nil
}

// CheckHistoryGroupsChanged performs a lightweight read-only os.Stat check on
// history_groups.json for the 2s background watcher loop.
func (c *CPACollector) CheckHistoryGroupsChanged() bool {
	path := strings.TrimSpace(c.cfg.HistoryGroupsFile)
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	c.groupsWatchMu.Lock()
	defer c.groupsWatchMu.Unlock()

	if err != nil {
		changed := c.lastGroupsWatchExists
		c.lastGroupsWatchExists = false
		c.lastGroupsWatchMtime = time.Time{}
		c.lastGroupsWatchSize = 0
		return changed
	}
	changed := !c.lastGroupsWatchExists || !info.ModTime().Equal(c.lastGroupsWatchMtime) || info.Size() != c.lastGroupsWatchSize
	c.lastGroupsWatchExists = true
	c.lastGroupsWatchMtime = info.ModTime()
	c.lastGroupsWatchSize = info.Size()
	return changed
}

// loadHistoryGroups loads and hot-reloads history_groups.json on demand.
// Missing file returns an empty valid config; malformed or invalid configs log a
// strictly sanitized error and retain the last valid config.
func (c *CPACollector) loadHistoryGroups() *parsedHistoryGroups {
	path := strings.TrimSpace(c.cfg.HistoryGroupsFile)
	if path == "" {
		return &parsedHistoryGroups{}
	}

	info, statErr := os.Stat(path)

	c.groupsLoadMu.Lock()
	defer c.groupsLoadMu.Unlock()

	if statErr != nil {
		if os.IsNotExist(statErr) {
			c.groupsLoaded = true
			c.lastGroupsLoadExists = false
			c.lastGroupsLoadMtime = time.Time{}
			c.lastGroupsLoadSize = 0
			c.lastValidGroups = &parsedHistoryGroups{}
			return c.lastValidGroups
		}
		if !c.groupsLoaded || c.lastGroupsLoadExists {
			log.Printf("[cpa] history_groups.json stat error; keeping previous valid config")
		}
		c.groupsLoaded = true
		c.lastGroupsLoadExists = false
		c.lastGroupsLoadMtime = time.Time{}
		c.lastGroupsLoadSize = 0
		if c.lastValidGroups != nil {
			return c.lastValidGroups
		}
		return &parsedHistoryGroups{}
	}

	if c.groupsLoaded && c.lastGroupsLoadExists && info.ModTime().Equal(c.lastGroupsLoadMtime) && info.Size() == c.lastGroupsLoadSize {
		if c.lastValidGroups != nil {
			return c.lastValidGroups
		}
		return &parsedHistoryGroups{}
	}

	raw, readErr := os.ReadFile(path)
	c.groupsLoaded = true
	c.lastGroupsLoadExists = true
	c.lastGroupsLoadMtime = info.ModTime()
	c.lastGroupsLoadSize = info.Size()

	if readErr != nil {
		log.Printf("[cpa] history_groups.json read error; keeping previous valid config")
		if c.lastValidGroups != nil {
			return c.lastValidGroups
		}
		return &parsedHistoryGroups{}
	}

	parsed, parseErr := parseHistoryGroupsJSON(raw, c.cfg.ContainerAuthDir)
	if parseErr != nil {
		log.Printf("[cpa] history_groups.json invalid (%s); keeping previous valid config", parseErr.Error())
		if c.lastValidGroups != nil {
			return c.lastValidGroups
		}
		return &parsedHistoryGroups{}
	}

	c.lastValidGroups = parsed
	return parsed
}

func (c *CPACollector) resolveWithFallback(
	cfg *parsedHistoryGroups,
	allAuths []*rawLoadedAuth,
	cpampAuthByFile map[string]cpampAuthFile,
	lamp *rawLamplighterState,
	prio *rawPriorityState,
	nowSec int64,
) ([]*internalCPAAccount, string) {
	accounts, sig, err := resolveLogicalCPAAccounts(cfg, c.cfg.ContainerAuthDir, allAuths, cpampAuthByFile, lamp, prio, nowSec)
	if err == nil {
		c.groupsLoadMu.Lock()
		c.lastValidResolvedGroups = cfg
		c.groupsLoadMu.Unlock()
		return accounts, sig
	}

	log.Printf("[cpa] history_groups.json resolution conflict (%s); keeping previous valid config", err.Error())

	c.groupsLoadMu.Lock()
	fallback := c.lastValidResolvedGroups
	c.groupsLoadMu.Unlock()

	if fallback != nil && fallback != cfg {
		if fbAccounts, fbSig, fbErr := resolveLogicalCPAAccounts(fallback, c.cfg.ContainerAuthDir, allAuths, cpampAuthByFile, lamp, prio, nowSec); fbErr == nil {
			return fbAccounts, fbSig
		}
	}
	emptyAccounts, emptySig, _ := resolveLogicalCPAAccounts(&parsedHistoryGroups{}, c.cfg.ContainerAuthDir, allAuths, cpampAuthByFile, lamp, prio, nowSec)
	return emptyAccounts, emptySig
}

func resolveLogicalCPAAccounts(
	cfg *parsedHistoryGroups,
	containerAuthDir string,
	allAuths []*rawLoadedAuth,
	cpampAuthByFile map[string]cpampAuthFile,
	lamp *rawLamplighterState,
	prio *rawPriorityState,
	nowSec int64,
) ([]*internalCPAAccount, string, error) {
	// Build lookup tables across all local auths (including disabled: true)
	authByFileExact := make(map[string]*rawLoadedAuth, len(allAuths))
	authByFileLower := make(map[string]*rawLoadedAuth, len(allAuths))
	authByEmailLower := make(map[string]*rawLoadedAuth, len(allAuths))
	authByIdx := make(map[string]*rawLoadedAuth, len(allAuths))

	for _, a := range allAuths {
		authByFileExact[a.fileName] = a
		authByFileLower[strings.ToLower(a.fileName)] = a
		if idx := strings.ToLower(strings.TrimSpace(a.authIndex)); idx != "" {
			authByIdx[idx] = a
		}
		if em := strings.ToLower(strings.TrimSpace(a.email)); em != "" {
			prev, exists := authByEmailLower[em]
			if !exists {
				authByEmailLower[em] = a
			} else if prev.disabled && !a.disabled {
				authByEmailLower[em] = a
			}
		}
	}

	// Build CPAMP auth-files lookups (including disabled files still returned by CPAMP)
	cpampByFileExact := make(map[string]cpampAuthFile, len(cpampAuthByFile))
	cpampByFileLower := make(map[string]cpampAuthFile, len(cpampAuthByFile))
	cpampByIdx := make(map[string]cpampAuthFile, len(cpampAuthByFile))
	cpampByEmailLower := make(map[string]cpampAuthFile, len(cpampAuthByFile))

	for name, cf := range cpampAuthByFile {
		prov := strings.ToLower(strings.TrimSpace(cf.Provider))
		if prov == "" {
			prov = strings.ToLower(strings.TrimSpace(cf.Type))
		}
		if prov != "" && prov != "antigravity" {
			continue
		}
		cpampByFileExact[name] = cf
		cpampByFileLower[strings.ToLower(name)] = cf
		if idx := strings.ToLower(parseRawStringOrInt(cf.AuthIndex)); idx != "" {
			cpampByIdx[idx] = cf
		}
		em := strings.ToLower(strings.TrimSpace(cf.Email))
		if em == "" {
			em = strings.ToLower(strings.TrimSpace(cf.Account))
		}
		if em != "" {
			if _, exists := cpampByEmailLower[em]; !exists {
				cpampByEmailLower[em] = cf
			}
		}
	}

	attachRecentBuckets := func(m *internalCPAMember) {
		// Respect member time slice when completely outside the recent 200m window
		if m.untilSec > 0 && nowSec > 0 && m.untilSec < nowSec-int64(cpampRecentWindowMinutes)*60 {
			return
		}
		if m.sinceSec > 0 && nowSec > 0 && m.sinceSec > nowSec {
			return
		}
		var cf cpampAuthFile
		var found bool
		if m.fileName != "" {
			if f, ok := cpampByFileExact[m.fileName]; ok {
				cf, found = f, true
			} else if f, ok := cpampByFileLower[strings.ToLower(m.fileName)]; ok {
				cf, found = f, true
			}
		}
		if !found && m.authIndex != "" {
			if f, ok := cpampByIdx[strings.ToLower(m.authIndex)]; ok {
				cf, found = f, true
			}
		}
		if !found {
			return
		}
		buckets, totOk, totFail, _ := normalizeCPAMPRecentBuckets(cf.RecentRequests)
		m.hasRecentBuckets = true
		m.recentBuckets = buckets
		m.recentWindowSuccess = totOk
		m.recentWindowFailure = totFail
	}

	groupedAuthIdx := map[string]string{} // resolved authIndex -> group ID
	var logical []*internalCPAAccount
	var sigParts []string

	if cfg != nil {
		for _, g := range cfg.Groups {
			resolvedMembers := make([]internalCPAMember, 0, len(g.Members))
			seenInGroup := map[string]struct{}{}
			activeCount := 0
			historicalCount := 0

			for mi, mDef := range g.Members {
				var mem internalCPAMember
				mem.provider = "antigravity"
				mem.configOrder = mi
				mem.sinceSec = mDef.sinceSec
				mem.untilSec = mDef.untilSec

				var localAuth *rawLoadedAuth
				switch mDef.kind {
				case memberRefFileName:
					if a, ok := authByFileExact[mDef.rawAccount]; ok {
						localAuth = a
					} else if a, ok := authByFileLower[strings.ToLower(mDef.rawAccount)]; ok {
						localAuth = a
					}
					if localAuth != nil {
						mem.fileName = localAuth.fileName
						mem.provider = localAuth.provider
						mem.email = localAuth.email
						mem.label = localAuth.label
						mem.projectID = localAuth.projectID
						mem.authIndex = localAuth.authIndex
						mem.active = !localAuth.disabled
					} else {
						mem.fileName = mDef.rawAccount
						mem.authIndex = computeCPAAuthIndex("antigravity", containerAuthDir, mDef.rawAccount)
						mem.active = false
						if cf, ok := cpampByFileExact[mem.fileName]; ok {
							enrichMemberFromCPAMP(&mem, cf)
						} else if cf, ok := cpampByFileLower[strings.ToLower(mem.fileName)]; ok {
							enrichMemberFromCPAMP(&mem, cf)
						} else if cf, ok := cpampByIdx[strings.ToLower(mem.authIndex)]; ok {
							enrichMemberFromCPAMP(&mem, cf)
						}
					}
				case memberRefEmail:
					if a, ok := authByEmailLower[mDef.normValue]; ok {
						localAuth = a
					}
					if localAuth != nil {
						mem.fileName = localAuth.fileName
						mem.provider = localAuth.provider
						mem.email = localAuth.email
						mem.label = localAuth.label
						mem.projectID = localAuth.projectID
						mem.authIndex = localAuth.authIndex
						mem.active = !localAuth.disabled
					} else if cf, ok := cpampByEmailLower[mDef.normValue]; ok {
						mem.email = mDef.rawAccount
						mem.label = mDef.rawAccount
						mem.fileName = strings.TrimSpace(cf.Name)
						if mem.fileName == "" {
							mem.fileName = "antigravity-" + mDef.rawAccount + ".json"
						}
						mem.authIndex = computeCPAAuthIndex("antigravity", containerAuthDir, mem.fileName)
						enrichMemberFromCPAMP(&mem, cf)
						mem.active = false
					} else {
						mem.email = mDef.rawAccount
						mem.label = mDef.rawAccount
						mem.fileName = "antigravity-" + mDef.rawAccount + ".json"
						mem.authIndex = computeCPAAuthIndex("antigravity", containerAuthDir, mem.fileName)
						mem.active = false
					}
				case memberRefAuthIndex:
					if a, ok := authByIdx[mDef.normValue]; ok {
						localAuth = a
					}
					if localAuth != nil {
						mem.fileName = localAuth.fileName
						mem.provider = localAuth.provider
						mem.email = localAuth.email
						mem.label = localAuth.label
						mem.projectID = localAuth.projectID
						mem.authIndex = localAuth.authIndex
						mem.active = !localAuth.disabled
					} else {
						mem.authIndex = mDef.normValue
						mem.active = false
						if cf, ok := cpampByIdx[mDef.normValue]; ok {
							enrichMemberFromCPAMP(&mem, cf)
						}
					}
				}

				if mem.label == "" {
					mem.label = mem.email
				}
				normIdx := strings.ToLower(strings.TrimSpace(mem.authIndex))
				if normIdx != "" {
					if _, dup := seenInGroup[normIdx]; dup {
						return nil, "", fmt.Errorf("group %q resolved duplicate member", g.ID)
					}
					if prevGroup, dup := groupedAuthIdx[normIdx]; dup {
						return nil, "", fmt.Errorf("resolved member belongs to multiple groups (%s and %s)", prevGroup, g.ID)
					}
					seenInGroup[normIdx] = struct{}{}
					groupedAuthIdx[normIdx] = g.ID
				}

				attachRecentBuckets(&mem)

				if mem.active {
					activeCount++
				} else {
					historicalCount++
				}
				resolvedMembers = append(resolvedMembers, mem)
			}

			// Canonical signature part for this configured group
			var memSigs []string
			for _, rm := range resolvedMembers {
				actFlag := "0"
				if rm.active {
					actFlag = "1"
				}
				memSigs = append(memSigs, fmt.Sprintf("%s:%s:%s:%d:%d", rm.authIndex, rm.fileName, actFlag, rm.sinceSec, rm.untilSec))
			}
			sigParts = append(sigParts, fmt.Sprintf("%s|%s|%s", g.ID, g.Scope, strings.Join(memSigs, ";")))

			// Groups with 0 active members are NOT emitted to the public board
			if activeCount == 0 {
				continue
			}

			// Choose logical tier (best tier among active members; tie-break by later configOrder)
			// and primary active member metadata.
			bestTier := "Unknown"
			bestTierRank := tierSortRank(bestTier)
			var primary internalCPAMember
			hasPrimary := false
			for _, rm := range resolvedMembers {
				if !rm.active {
					continue
				}
				t := resolveCPATier(rm.authIndex, prio, lamp)
				r := tierSortRank(t)
				if !hasPrimary || r < bestTierRank || (r == bestTierRank && rm.configOrder >= primary.configOrder) {
					bestTier = t
					bestTierRank = r
					primary = rm
					hasPrimary = true
				}
			}

			hasRecent, buckets, totOk, totFail, rate := mergeMemberRecentBuckets(resolvedMembers)
			var sharedMeta *AntigravitySharedHistoryMeta
			if len(resolvedMembers) > 1 {
				sharedMeta = &AntigravitySharedHistoryMeta{
					ActiveMembers:     activeCount,
					HistoricalMembers: historicalCount,
					Scope:             g.Scope,
				}
			}

			logical = append(logical, &internalCPAAccount{
				fileName:            primary.fileName,
				provider:            primary.provider,
				email:               primary.email,
				label:               primary.label,
				projectID:           primary.projectID,
				authIndex:           primary.authIndex,
				disabled:            false,
				tier:                bestTier,
				groupID:             g.ID,
				groupScope:          g.Scope,
				sortKey:             "group:" + g.ID,
				members:             resolvedMembers,
				sharedHistory:       sharedMeta,
				hasRecentBuckets:    hasRecent,
				recentBuckets:       buckets,
				recentWindowSuccess: totOk,
				recentWindowFailure: totFail,
				recentWindowRate:    rate,
			})
		}
	}

	// Standalone active accounts not belonging to any group
	for _, a := range allAuths {
		if a.disabled {
			continue
		}
		normIdx := strings.ToLower(strings.TrimSpace(a.authIndex))
		if normIdx != "" {
			if _, claimed := groupedAuthIdx[normIdx]; claimed {
				continue
			}
		}
		mem := internalCPAMember{
			fileName:    a.fileName,
			provider:    a.provider,
			email:       a.email,
			label:       a.label,
			projectID:   a.projectID,
			authIndex:   a.authIndex,
			active:      true,
			configOrder: 0,
		}
		if mem.label == "" {
			mem.label = mem.email
		}
		attachRecentBuckets(&mem)

		var rate *float64
		if mem.hasRecentBuckets {
			if tot := mem.recentWindowSuccess + mem.recentWindowFailure; tot > 0 {
				rate = floatPtr(round2(clampPercent(float64(mem.recentWindowSuccess) / float64(tot) * 100.0)))
			}
		}

		logical = append(logical, &internalCPAAccount{
			fileName:            mem.fileName,
			provider:            mem.provider,
			email:               mem.email,
			label:               mem.label,
			projectID:           mem.projectID,
			authIndex:           mem.authIndex,
			disabled:            false,
			tier:                resolveCPATier(mem.authIndex, prio, lamp),
			sortKey:             "acct:" + stableHashHex(mem.authIndex),
			members:             []internalCPAMember{mem},
			hasRecentBuckets:    mem.hasRecentBuckets,
			recentBuckets:       mem.recentBuckets,
			recentWindowSuccess: mem.recentWindowSuccess,
			recentWindowFailure: mem.recentWindowFailure,
			recentWindowRate:    rate,
		})
	}

	// Stable sort: tier (Ultra -> Pro -> Free -> Unknown), then sortKey ("group:<id>" / "acct:<hash>")
	sort.Slice(logical, func(i, j int) bool {
		ri, rj := tierSortRank(logical[i].tier), tierSortRank(logical[j].tier)
		if ri != rj {
			return ri < rj
		}
		return logical[i].sortKey < logical[j].sortKey
	})

	// Assign stable anonymous code names
	tierSeq := map[string]int{}
	for idx, acc := range logical {
		tierSeq[acc.tier]++
		n := tierSeq[acc.tier]
		acc.codeName = fmt.Sprintf("AG-%s #%d", acc.tier, n)
		acc.publicID = fmt.Sprintf("ag-%s-%d", strings.ToLower(acc.tier), n)
		acc.rowKey = fmt.Sprintf("ag-row-%d", idx)
	}

	var groupsSig string
	if len(sigParts) > 0 {
		sort.Strings(sigParts)
		sum := sha256.Sum256([]byte(strings.Join(sigParts, "\n")))
		groupsSig = hex.EncodeToString(sum[:])[:16]
	}
	return logical, groupsSig, nil
}

func enrichMemberFromCPAMP(mem *internalCPAMember, cf cpampAuthFile) {
	if idx := parseRawStringOrInt(cf.AuthIndex); idx != "" {
		mem.authIndex = idx
	}
	if mem.fileName == "" && strings.TrimSpace(cf.Name) != "" {
		mem.fileName = strings.TrimSpace(cf.Name)
	}
	if mem.label == "" && strings.TrimSpace(cf.Label) != "" {
		mem.label = strings.TrimSpace(cf.Label)
	}
	if mem.email == "" {
		if strings.TrimSpace(cf.Email) != "" {
			mem.email = strings.TrimSpace(cf.Email)
		} else if strings.TrimSpace(cf.Account) != "" {
			mem.email = strings.TrimSpace(cf.Account)
		}
	}
	if mem.projectID == "" && strings.TrimSpace(cf.ProjectID) != "" {
		mem.projectID = strings.TrimSpace(cf.ProjectID)
	}
}

func mergeMemberRecentBuckets(members []internalCPAMember) (bool, []AntigravityRecentBucket, int64, int64, *float64) {
	baseIdx := -1
	for i, m := range members {
		if m.hasRecentBuckets && m.active {
			baseIdx = i
			break
		}
	}
	if baseIdx < 0 {
		for i, m := range members {
			if m.hasRecentBuckets {
				baseIdx = i
				break
			}
		}
	}
	if baseIdx < 0 {
		return false, nil, 0, 0, nil
	}

	out := make([]AntigravityRecentBucket, cpampRecentBucketCount)
	copy(out, members[baseIdx].recentBuckets)

	slotByTime := make(map[string]int, cpampRecentBucketCount)
	for i, b := range out {
		if b.Time != "" {
			slotByTime[b.Time] = i
		}
	}

	for i, m := range members {
		if i == baseIdx || !m.hasRecentBuckets {
			continue
		}
		for slotIdx, b := range m.recentBuckets {
			if slotIdx >= cpampRecentBucketCount {
				break
			}
			dst := slotIdx
			if b.Time != "" {
				if mapped, ok := slotByTime[b.Time]; ok {
					dst = mapped
				} else if out[dst].Time == "" {
					out[dst].Time = b.Time
					slotByTime[b.Time] = dst
				}
			}
			out[dst].Success += b.Success
			out[dst].Failed += b.Failed
		}
	}

	var totOk, totFail int64
	for _, b := range out {
		totOk += b.Success
		totFail += b.Failed
	}
	var rate *float64
	if tot := totOk + totFail; tot > 0 {
		rate = floatPtr(round2(clampPercent(float64(totOk) / float64(tot) * 100.0)))
	}
	return true, out, totOk, totFail, rate
}

func intersectMemberRangeMs(fromMs, toMs int64, m internalCPAMember) (int64, int64, bool) {
	if fromMs >= toMs {
		return 0, 0, false
	}
	lo := fromMs
	hi := toMs
	if m.sinceSec > 0 {
		sMs := m.sinceSec * 1000
		if sMs > lo {
			lo = sMs
		}
	}
	if m.untilSec > 0 {
		uMs := m.untilSec * 1000
		if uMs < hi {
			hi = uMs
		}
	}
	if lo >= hi {
		return 0, 0, false
	}
	return lo, hi, true
}
