package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestAllowanceCalendarBoundaries(t *testing.T) {
	for _, tc := range []struct{ period, now, start, end string }{
		{"daily", "2028-03-01T00:15:00+01:00", "2028-02-29", "2028-03-01"},
		{"weekly", "2027-01-03T23:59:59Z", "2026-12-28", "2027-01-04"},
		{"weekly", "2027-01-04T00:00:00Z", "2027-01-04", "2027-01-11"},
		{"monthly", "2028-02-29T20:59:59Z", "2028-02-01", "2028-03-01"},
		{"monthly", "2026-12-17T03:59:59Z", "2026-12-01", "2027-01-01"},
	} {
		now, _ := time.Parse(time.RFC3339, tc.now)
		s, e := (tokenLimit{1, tc.period}).window(now)
		if s.Format(time.RFC3339) != tc.start+"T00:00:00Z" || e.Format(time.RFC3339) != tc.end+"T00:00:00Z" {
			t.Errorf("%s: %v to %v", tc.period, s, e)
		}
	}
	for _, l := range []tokenLimit{{-1, "daily"}, {0, "never"}, {12, "hourly"}, {maxTokens + 1, "monthly"}} {
		if l.valid() {
			t.Errorf("accepted %+v", l)
		}
	}
}

func TestUsageTransactions(t *testing.T) {
	var u tokenStore
	path := filepath.Join(t.TempDir(), "state ?#%")
	if err := u.open(path, true); err != nil {
		t.Fatal(err)
	}
	defer u.close()
	at := time.Now().UTC().Truncate(time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := u.add("a", fmt.Sprint(i%10), at, 4); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := u.add("b", "0", at, 7); err != nil {
		t.Fatal(err)
	}
	u.close()
	if err := u.open(path, false); err != nil {
		t.Fatal(err)
	}
	if err := u.add("a", "3", at, 4); err != nil {
		t.Fatal(err)
	}
	check := func(key, period string, when time.Time, total int64) {
		t.Helper()
		v, err := u.read(key, tokenLimit{1, period}, when)
		if err != nil || v.Used != total || (v.ResetAt == nil) != (period == "never") {
			t.Fatalf("%s %s: %+v %v", key, period, v, err)
		}
	}
	check("a", "daily", at, 40)
	check("a", "daily", at.AddDate(0, 0, 1), 0)
	check("a", "weekly", at.AddDate(0, 0, 7), 0)
	check("a", "monthly", at.AddDate(0, 1, 0), 0)
	check("a", "never", at.AddDate(0, 2, 0), 40)
	if err := u.reset("a", at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := u.add("a", "late", at, 123); err != nil {
		t.Fatal(err)
	}
	if err := u.add("a", "fresh", at.Add(2*time.Second), 8); err != nil {
		t.Fatal(err)
	}
	check("a", "never", at.Add(3*time.Second), 8)
	check("b", "never", at, 7)
}

func TestUsageSummaryMatchesWindows(t *testing.T) {
	var u tokenStore
	if err := u.open(filepath.Join(t.TempDir(), "settings"), true); err != nil {
		t.Fatal(err)
	}
	defer u.close()
	at := time.Now().UTC()
	limits := map[string]tokenLimit{"today": {15, "daily"}, "all": {20, "never"}, "empty": {30, "monthly"}, "failed": {1, "weekly"}}
	for _, scope := range []string{"today", "all", "removed", "failed"} {
		if err := u.add(scope, "1", at.AddDate(0, 0, -1), 20); err != nil {
			t.Fatal(err)
		}
		if err := u.add(scope, "2", at, 15); err != nil {
			t.Fatal(err)
		}
		if err := u.add(scope, "3", at, 0); err != nil {
			t.Fatal(err)
		}
	}
	u.failed["failed"] = map[[32]byte]bool{{}: true}
	values, err := u.summary(limits, at)
	if err != nil || len(values) != 3 {
		t.Fatalf("summary: %v %v", values, err)
	}
	for _, scope := range []string{"today", "all", "empty"} {
		single, err := u.read(scope, limits[scope], at)
		v, ok := values[scope]
		if err != nil || !ok || v.Used != single.Used || v.Unreported != single.Unreported || (v.ResetAt == nil) != (single.ResetAt == nil) || (v.ResetAt != nil && !v.ResetAt.Equal(*single.ResetAt)) {
			t.Fatalf("%s: %v vs %v, %v", scope, v, single, err)
		}
	}
}

func TestLimitsDoNotGrantAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	key := "synthetic-key"
	scope := usageScope(key)
	s := emptySettings()
	s.Limits = map[string]tokenLimit{scope: {40, "never"}}
	state, err := compileSettings(s)
	if err != nil {
		t.Fatal(err)
	}
	if !state.allows(scope, "direct") || state.allows("", "direct") {
		t.Fatal("unexpected default permissions")
	}
	a := &application{path: path}
	defer a.drain()
	a.activate(state)
	check := func(want int) {
		t.Helper()
		result := a.checkAllowance(scope, s.Limits[scope])
		if result.StatusCode != want || result.Terminate != (want != 0) || result.ResponseHeaders.Get("Retry-After") != "" {
			t.Errorf("unexpected decision %+v", result)
		}
	}
	check(503) // A missing ledger on restart must not give a new allowance.
	if _, err := os.Stat(path + ".usage.sqlite"); !os.IsNotExist(err) {
		t.Fatal("auto-created a missing ledger")
	}
	if err := a.usage.open(path, true); err != nil {
		t.Fatal(err)
	}
	check(0)
	event := func(id, provider, k string, tokens int64) {
		t.Helper()
		r := pluginapi.UsageRecord{RequestID: id, TraceID: "same-trace", APIKey: k, IsNativeKey: true, Generate: true, RequestedAt: time.Now(), Provider: provider,
			Detail: pluginapi.UsageDetail{TotalTokens: tokens, CachedTokens: 12, ReasoningTokens: 8}}
		b, _ := json.Marshal(r)
		if err := a.recordUsage(b); err != nil {
			t.Fatal(err)
		}
	}
	event("1", pluginID, key, 123)
	event("2", "mock", "other", 80)
	event("3", "mock", key, 27)
	event("3", "mock", key, 27)
	event("4", "mock", key, 0)
	check(0)
	v, err := a.usage.read(scope, s.Limits[scope], time.Now())
	if err != nil || v.Used != 27 || v.Unreported != 1 {
		t.Fatalf("usage %+v %v", v, err)
	}
	event("5", "mock", key, 13)
	check(429)
	s.Keys[scope] = grants{}
	deny, err := compileSettings(s)
	if err != nil || deny.allows(scope, "direct") {
		t.Fatal("empty grants must still deny access")
	}
}
