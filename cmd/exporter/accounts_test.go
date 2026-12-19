package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alliprice/headroom/internal/cliproxy"
	"github.com/alliprice/headroom/internal/parse"
	"github.com/alliprice/headroom/internal/provider"
	dto "github.com/prometheus/client_model/go"
)

func fullResult() *provider.FetchResult {
	res := testResult(6)
	res.Plan = "Ultra"
	res.Extra = &parse.ExtraUsage{Utilization: 50, UsedCredits: 100, MonthlyLimit: 200}
	res.Credits = []parse.Credit{{
		Key:              "iguana_necktie",
		Name:             "Cloud sessions",
		LimitDollars:     250,
		UsedDollars:      250.09,
		RemainingDollars: 0,
		ExpiresAt:        "2026-11-05T07:59:00+00:00",
	}}
	return res
}

func freshState(id, account string, res *provider.FetchResult) *providerState {
	return &providerState{
		prov:        provider.Provider{ID: id},
		interval:    20 * time.Minute,
		maxAge:      75 * time.Minute,
		account:     account,
		lastResult:  res,
		lastFetch:   time.Now().Add(-time.Minute),
		lastSuccess: true,
	}
}

func labelNames(m *dto.Metric) []string {
	names := make([]string, 0, len(m.Label))
	for _, l := range m.Label {
		names = append(names, l.GetName())
	}
	sort.Strings(names)
	return names
}

func TestEveryFamilyHasExactLabelSet(t *testing.T) {
	quota := []string{"account", "category", "provider"}
	scrape := []string{"account", "provider"}
	credit := []string{"account", "credit", "provider"}
	plan := []string{"account", "plan", "provider"}
	want := map[string][]string{
		"llm_quota_utilization_ratio":         quota,
		"llm_quota_glide_ratio":               quota,
		"llm_quota_headroom_ratio":            quota,
		"llm_quota_glide_hours":               quota,
		"llm_quota_headroom_hours":            quota,
		"llm_quota_sleep_recovery_ratio":      quota,
		"llm_quota_adjusted_headroom_ratio":   quota,
		"llm_quota_reset_timestamp_seconds":   quota,
		"llm_quota_window_seconds":            quota,
		"llm_extra_utilization_ratio":         scrape,
		"llm_extra_glide_ratio":               scrape,
		"llm_extra_used_dollars":              scrape,
		"llm_extra_limit_dollars":             scrape,
		"llm_credit_limit_dollars":            credit,
		"llm_credit_used_dollars":             credit,
		"llm_credit_remaining_dollars":        credit,
		"llm_credit_expiry_timestamp_seconds": credit,
		"llm_plan_info":                       plan,
		"llm_scrape_success":                  scrape,
		"llm_scrape_fresh":                    scrape,
		"llm_scrape_timestamp_seconds":        scrape,
	}
	if len(want) != len(allDescs) {
		t.Fatalf("test covers %d families, collector describes %d", len(want), len(allDescs))
	}

	families := gatherState(t, freshState("claude", "dprice@gmail.com", fullResult()))
	for name, labels := range want {
		family, ok := families[name]
		if !ok {
			t.Errorf("family %s not emitted", name)
			continue
		}
		for _, m := range family.Metric {
			if got := labelNames(m); strings.Join(got, ",") != strings.Join(labels, ",") {
				t.Errorf("%s labels = %v, want %v", name, got, labels)
			}
			for _, l := range m.Label {
				if l.GetValue() == "" {
					t.Errorf("%s has an empty %s label", name, l.GetName())
				}
			}
		}
	}
	for name := range families {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected family %s", name)
		}
	}
}

func TestAccountLabel(t *testing.T) {
	for in, want := range map[string]string{
		" DPrice@Gmail.com ": "dprice@gmail.com",
		"alli@sibilance.io":  "alli@sibilance.io",
		"":                   "unknown",
		"   ":                "unknown",
	} {
		if got := accountLabel(in); got != want {
			t.Errorf("accountLabel(%q) = %q, want %q", in, got, want)
		}
	}
	// A state with no account resolved still labels its series.
	families := gatherState(t, freshState("antigravity", "", testResult(6)))
	if got := gaugeWith(t, families, "llm_scrape_fresh", map[string]string{"provider": "antigravity", "account": "unknown"}); got != 1 {
		t.Fatalf("llm_scrape_fresh = %v", got)
	}
}

func TestCreditGauges(t *testing.T) {
	state := freshState("claude", "dprice@gmail.com", fullResult())
	families := gatherState(t, state)
	labels := map[string]string{"provider": "claude", "account": "dprice@gmail.com", "credit": "Cloud sessions"}
	for name, want := range map[string]float64{
		"llm_credit_limit_dollars":            250,
		"llm_credit_used_dollars":             250.09,
		"llm_credit_remaining_dollars":        0,
		"llm_credit_expiry_timestamp_seconds": float64(time.Date(2026, 11, 5, 7, 59, 0, 0, time.UTC).Unix()),
	} {
		if got := gaugeWith(t, families, name, labels); got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	// A credit is not a quota window.
	if _, ok := families["llm_quota_utilization_ratio"]; ok {
		for _, m := range families["llm_quota_utilization_ratio"].Metric {
			for _, l := range m.Label {
				if l.GetName() == "category" && l.GetValue() == "Cloud sessions" {
					t.Fatal("credit emitted as a quota category")
				}
			}
		}
	}

	// Credits go stale with the rest of the cache.
	state.lastFetch = time.Now().Add(-76 * time.Minute)
	assertNoUsageMetrics(t, gatherState(t, state))
}

// A bucket with no running window (Antigravity reports no reset for an
// untouched one) shows its usage but no pacing.
func TestCollectUnstartedWindow(t *testing.T) {
	res := &provider.FetchResult{Categories: []parse.Category{{
		Key: "antigravity_3p_5h", Name: "Claude/GPT Session", Utilization: 0, ResetsAt: "", WindowSeconds: 5 * 3600,
	}}}
	families := gatherState(t, freshState("antigravity", "", res))
	labels := map[string]string{"category": "Claude/GPT Session"}
	for _, name := range []string{
		"llm_quota_utilization_ratio", "llm_quota_glide_ratio", "llm_quota_headroom_ratio",
		"llm_quota_glide_hours", "llm_quota_headroom_hours",
		"llm_quota_sleep_recovery_ratio", "llm_quota_adjusted_headroom_ratio",
	} {
		if got := gaugeWith(t, families, name, labels); got != 0 {
			t.Errorf("%s = %v, want 0", name, got)
		}
	}
	if got := gaugeWith(t, families, "llm_quota_window_seconds", labels); got != 5*3600 {
		t.Errorf("window = %v", got)
	}
	if _, ok := families["llm_quota_reset_timestamp_seconds"]; ok {
		t.Error("an empty reset time emitted a reset timestamp")
	}
}

// One repeated name would fail the Gather for every provider.
func TestCollectDropsRepeatedNames(t *testing.T) {
	res := fullResult()
	res.Categories = append(res.Categories, res.Categories[0])
	res.Credits = append(res.Credits, res.Credits[0])
	families := gatherState(t, freshState("claude", "dprice@gmail.com", res))
	gaugeWith(t, families, "llm_quota_utilization_ratio", map[string]string{"category": "Weekly"})
	gaugeWith(t, families, "llm_credit_limit_dollars", map[string]string{"credit": "Cloud sessions"})
}

func TestNextDelay(t *testing.T) {
	interval := 20 * time.Minute
	for _, tt := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"success", nil, interval},
		{"plain error", errors.New("API error: 500"), interval},
		{"unavailable", errUnavailable, interval},
		{"shorter wait", &provider.RetryAfterError{Wait: time.Minute, Err: errors.New("429")}, interval},
		{"equal wait", &provider.RetryAfterError{Wait: interval, Err: errors.New("429")}, interval},
		{"longer wait", &provider.RetryAfterError{Wait: 2593 * time.Second, Err: errors.New("429")}, 2593 * time.Second},
		{"wrapped wait", fmt.Errorf("Claude: %w", &provider.RetryAfterError{Wait: time.Hour, Err: errors.New("429")}), time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextDelay(interval, tt.err); got != tt.want {
				t.Fatalf("nextDelay = %s, want %s", got, tt.want)
			}
		})
	}
}

// The default Claude max_age has to outlast the longest gap a Retry-After
// produces: success at T, a 429 at T+20m saying 2593s, next poll at about
// T+63m.
func TestClaudeCacheOutlastsRetryAfter(t *testing.T) {
	interval, maxAge, err := defaultConfig().providerConfig("claude").durations()
	if err != nil {
		t.Fatal(err)
	}
	if maxAge != 75*time.Minute {
		t.Fatalf("Claude max_age = %s, want 75m", maxAge)
	}
	success := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	state := &providerState{interval: interval, maxAge: maxAge, lastResult: testResult(6), lastFetch: success}

	limited := success.Add(interval)
	nextPoll := limited.Add(nextDelay(interval, &provider.RetryAfterError{Wait: 2593 * time.Second, Err: errors.New("429")}))
	if gap := nextPoll.Sub(success); gap < 63*time.Minute || gap > 64*time.Minute {
		t.Fatalf("next poll at +%s, want about +63m", gap)
	}
	if !state.fresh(nextPoll) {
		t.Fatalf("cache is stale at the next poll (+%s)", nextPoll.Sub(success))
	}
	if state.fresh(success.Add(maxAge + time.Nanosecond)) {
		t.Fatal("cache is fresh past max_age")
	}
}

// The loop itself waits out a Retry-After instead of its interval, and stops
// when halted.
func TestRunHonorsRetryAfterAndStops(t *testing.T) {
	for _, tt := range []struct {
		name     string
		err      error
		minCalls int32
		maxCalls int32
	}{
		{"retry after", &provider.RetryAfterError{Wait: time.Hour, Err: errors.New("429")}, 1, 1},
		{"plain error", errors.New("boom"), 3, 1000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			state := newLocalState(provider.Provider{
				ID: "claude",
				Fetch: func() (*provider.FetchResult, bool, error) {
					calls.Add(1)
					return nil, false, tt.err
				},
			}, nil, 5*time.Millisecond, time.Minute)

			done := make(chan struct{})
			go func() { state.run(); close(done) }()
			time.Sleep(100 * time.Millisecond)
			state.halt()
			state.halt() // idempotent
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("run did not stop after halt")
			}
			if n := calls.Load(); n < tt.minCalls || n > tt.maxCalls {
				t.Fatalf("Fetch called %d times, want %d..%d", n, tt.minCalls, tt.maxCalls)
			}
		})
	}
}

// --- local identity ---

func TestIdentityChangeResetsCache(t *testing.T) {
	var mu sync.Mutex
	email := "dprice@gmail.com"
	identity := func() string {
		mu.Lock()
		defer mu.Unlock()
		return email
	}
	fetches := 0
	mc := newMultiCollector()
	state := mc.addLocal(provider.Provider{
		ID: "claude",
		Fetch: func() (*provider.FetchResult, bool, error) {
			fetches++
			return nil, false, errors.New("offline")
		},
	}, identity, 20*time.Minute, 75*time.Minute)
	if got := state.key().account; got != "dprice@gmail.com" {
		t.Fatalf("initial account = %q", got)
	}

	state.lastResult, state.lastFetch, state.lastSuccess = testResult(6), time.Now(), true
	state.fetch() // same login: cache kept despite the failure
	if state.lastResult == nil {
		t.Fatal("unchanged login dropped the cache")
	}

	mu.Lock()
	email = "Alli@Sibilance.io"
	mu.Unlock()
	state.fetch()
	if state.lastResult != nil || !state.lastFetch.IsZero() || state.lastSuccess {
		t.Fatal("a new login kept the previous account's cache")
	}
	if got := state.key().account; got != "alli@sibilance.io" {
		t.Fatalf("account = %q, want the new login, lowercased", got)
	}
	if fetches != 2 {
		t.Fatalf("Fetch called %d times, want 2", fetches)
	}
	families := gatherCollector(t, mc)
	if got := gaugeWith(t, families, "llm_scrape_fresh", map[string]string{"account": "alli@sibilance.io"}); got != 0 {
		t.Fatalf("new account fresh = %v, want 0", got)
	}
}

// --- remote planning ---

type fakeLister struct {
	mu    sync.Mutex
	creds []cliproxy.Credential
	err   error
}

func (f *fakeLister) set(creds []cliproxy.Credential, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creds, f.err = creds, err
}

func (f *fakeLister) Credentials(context.Context) ([]cliproxy.Credential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cliproxy.Credential(nil), f.creds...), f.err
}

func claudeCred(name, email string) cliproxy.Credential {
	return cliproxy.Credential{Name: name, Provider: "claude", Email: email, AuthIndex: "idx-" + name, Status: "active"}
}

func claudeOnly(id string) bool { return id == "claude" }

func TestPlanRemoteSkips(t *testing.T) {
	disabled := claudeCred("c-disabled", "off@example.com")
	disabled.Disabled = true
	unavailable := claudeCred("c-busy", "busy@example.com")
	unavailable.Status = "unavailable"
	creds := []cliproxy.Credential{
		claudeCred("claude-1fd47d36-dprice@gmail.com.json", "DPrice@gmail.com"), // may also be logged in locally
		claudeCred("claude-3334dadd-alli@sibilance.io.json", "alli@sibilance.io"),
		{Name: "codex-69fac321-dprice@gmail.com-pro.json", Provider: "codex", Email: "dprice@gmail.com", AuthIndex: "f6"},
		disabled,
		unavailable,
	}

	plan := planRemote(creds, nil, claudeOnly)
	if len(plan) != 3 {
		t.Fatalf("plan = %v, want dprice, alli and the unavailable one", plan)
	}
	if got := plan[stateKey{"claude", "alli@sibilance.io"}].Name; got != "claude-3334dadd-alli@sibilance.io.json" {
		t.Errorf("alli credential = %q", got)
	}
	// A local login does not hide the proxy's credential for the same account.
	if _, ok := plan[stateKey{"claude", "dprice@gmail.com"}]; !ok {
		t.Error("an account that is also logged in locally was skipped")
	}
	if _, ok := plan[stateKey{"claude", "busy@example.com"}]; !ok {
		t.Error("an unavailable credential was skipped")
	}
}

func TestPlanRemoteDuplicates(t *testing.T) {
	a := claudeCred("b-second", "alli@sibilance.io")
	b := claudeCred("a-first", "ALLI@sibilance.io")
	key := stateKey{"claude", "alli@sibilance.io"}

	if got := planRemote([]cliproxy.Credential{a, b}, nil, claudeOnly)[key]; got.Name != b.Name {
		t.Errorf("fresh plan chose %q, want the lowest name", got.Name)
	}
	polled := map[stateKey]cliproxy.Credential{key: a}
	for _, order := range [][]cliproxy.Credential{{a, b}, {b, a}} {
		if got := planRemote(order, polled, claudeOnly)[key]; got.Name != a.Name {
			t.Errorf("plan chose %q, want the one already polled", got.Name)
		}
	}
	// The polled one vanished: fall back to the lowest remaining name.
	c := claudeCred("c-third", "alli@sibilance.io")
	if got := planRemote([]cliproxy.Credential{c, b}, polled, claudeOnly)[key]; got.Name != b.Name {
		t.Errorf("plan chose %q after the polled one vanished, want a-first", got.Name)
	}
}

type remoteHarness struct {
	mc     *multiCollector
	lister *fakeLister

	mu      sync.Mutex
	started []*providerState
}

// newRemoteHarness wires fake remote states to a fake listing. The states'
// provider fails, so a fetch here never reaches a network, and starting a
// state only records it.
func newRemoteHarness(t *testing.T) *remoteHarness {
	t.Helper()
	h := &remoteHarness{mc: newMultiCollector(), lister: &fakeLister{}}
	h.mc.startState = func(s *providerState) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.started = append(h.started, s)
	}
	factories := map[string]remoteFactory{
		"claude": func(cred cliproxy.Credential) *providerState {
			s := newRemoteState(provider.Provider{
				ID: "claude",
				Fetch: func() (*provider.FetchResult, bool, error) {
					return nil, false, errors.New("no upstream in unit tests")
				},
			}, cred, 20*time.Minute, 75*time.Minute)
			s.cooldown = claudeCooldownResult
			return s
		},
	}
	h.mc.enableRemote(h.lister, factories, time.Minute)
	return h
}

func (h *remoteHarness) reconcile(t *testing.T) {
	t.Helper()
	if err := h.mc.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (h *remoteHarness) remoteNames() []string {
	_, remote := h.mc.states()
	var names []string
	for _, s := range remote {
		names = append(names, s.currentCredential().Name)
	}
	return names
}

func (h *remoteHarness) startedNames() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var names []string
	for _, s := range h.started {
		names = append(names, s.currentCredential().Name)
	}
	return strings.Join(names, ",")
}

func (h *remoteHarness) remoteState(account string) *providerState {
	h.mc.mu.Lock()
	defer h.mc.mu.Unlock()
	return h.mc.remote[stateKey{"claude", account}]
}

func halted(s *providerState) bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

func TestReconcileStartsAddedAndHaltsRemoved(t *testing.T) {
	h := newRemoteHarness(t)
	h.mc.addLocal(provider.Provider{ID: "claude"}, func() string { return "dprice@gmail.com" }, 20*time.Minute, 75*time.Minute)

	alli := claudeCred("claude-alli", "alli@sibilance.io")
	other := claudeCred("claude-other", "other@example.com")
	h.lister.set([]cliproxy.Credential{claudeCred("claude-dprice", "dprice@gmail.com"), alli, other}, nil)
	h.reconcile(t)
	if got := h.remoteNames(); strings.Join(got, ",") != "claude-alli,claude-dprice,claude-other" {
		t.Fatalf("remote = %v, want all three, including the one logged in locally", got)
	}
	if got := h.startedNames(); got != "claude-alli,claude-dprice,claude-other" {
		t.Fatalf("started = %s, want each added state once", got)
	}
	firstAlli, firstOther := h.remoteState("alli@sibilance.io"), h.remoteState("other@example.com")
	if halted(firstAlli) || halted(firstOther) {
		t.Fatal("a new state was halted")
	}

	// A listing that omits a credential halts its state; the others keep theirs.
	h.lister.set([]cliproxy.Credential{claudeCred("claude-dprice", "dprice@gmail.com"), alli}, nil)
	h.reconcile(t)
	if got := h.remoteNames(); strings.Join(got, ",") != "claude-alli,claude-dprice" {
		t.Fatalf("remote = %v, want alli and dprice", got)
	}
	if !halted(firstOther) || halted(firstAlli) {
		t.Fatalf("halted: other %v alli %v; want other only", halted(firstOther), halted(firstAlli))
	}
	if h.remoteState("alli@sibilance.io") != firstAlli {
		t.Fatal("a still-listed credential got a new state")
	}
	if got := h.startedNames(); got != "claude-alli,claude-dprice,claude-other" {
		t.Fatalf("started = %s after a removal, want no new start", got)
	}

	// The same account under a different credential is a new state.
	rekeyed := alli
	rekeyed.AuthIndex = "idx-rekeyed"
	h.lister.set([]cliproxy.Credential{claudeCred("claude-dprice", "dprice@gmail.com"), rekeyed}, nil)
	h.reconcile(t)
	if !halted(firstAlli) || h.remoteState("alli@sibilance.io") == firstAlli {
		t.Fatal("a new credential for an account did not replace its state")
	}
	if got := h.startedNames(); got != "claude-alli,claude-dprice,claude-other,claude-alli" {
		t.Fatalf("started = %s, want the replacement started", got)
	}
}

func TestReconcileRecordsListingAndLogsQuotaCooldown(t *testing.T) {
	logs := captureLog(t)
	h := newRemoteHarness(t)
	alli := claudeCred("claude-alli", "alli@sibilance.io")
	h.lister.set([]cliproxy.Credential{alli}, nil)
	h.reconcile(t)
	s := h.remoteState("alli@sibilance.io")
	s.mu.RLock()
	first := s.listedAt
	s.mu.RUnlock()
	if first.IsZero() {
		t.Fatal("a new state has no listing time")
	}
	if strings.Contains(logs.String(), "cooldown") {
		t.Fatalf("a credential outside a cooldown logged one:\n%s", logs)
	}

	until := time.Now().Add(2 * time.Hour)
	alli.QuotaCooldownUntil = until
	alli.Status = "unavailable" // a status change is not a new credential
	h.lister.set([]cliproxy.Credential{alli}, nil)
	h.reconcile(t)
	if h.remoteState("alli@sibilance.io") != s {
		t.Fatal("a cooldown replaced the state")
	}
	if got := s.currentCredential(); !got.QuotaCooldownUntil.Equal(until) || got.Status != "unavailable" {
		t.Fatalf("credential = %#v, want the new listing's", got)
	}
	s.mu.RLock()
	second := s.listedAt
	s.mu.RUnlock()
	if second.Before(first) || second.Equal(time.Time{}) {
		t.Fatalf("listedAt went from %s to %s", first, second)
	}
	enter := "[claude alli@sibilance.io via cliproxy] in quota cooldown until " + until.Local().Format(time.RFC3339)
	if got := strings.Count(logs.String(), enter); got != 1 {
		t.Fatalf("entering the cooldown logged %d times, want once:\n%s", got, logs)
	}

	h.reconcile(t) // still in the cooldown: nothing new to say
	if got := strings.Count(logs.String(), "cooldown"); got != 1 {
		t.Fatalf("a repeated listing logged again:\n%s", logs)
	}

	alli.QuotaCooldownUntil = time.Time{}
	h.lister.set([]cliproxy.Credential{alli}, nil)
	h.reconcile(t)
	if !strings.Contains(logs.String(), "[claude alli@sibilance.io via cliproxy] quota cooldown ended") {
		t.Fatalf("leaving the cooldown was not logged:\n%s", logs)
	}

	// A state that first appears in a cooldown says so.
	other := claudeCred("claude-other", "other@example.com")
	other.QuotaCooldownUntil = time.Now().Add(time.Hour)
	h.lister.set([]cliproxy.Credential{alli, other}, nil)
	h.reconcile(t)
	if !strings.Contains(logs.String(), "[claude other@example.com via cliproxy] in quota cooldown until ") {
		t.Fatalf("a new state in a cooldown did not log it:\n%s", logs)
	}
}

// Remote reads are the states' own: a listing, failed or not, never decides
// whether one succeeded.
func TestFailedListingLeavesRemoteStatesAlone(t *testing.T) {
	h := newRemoteHarness(t)
	h.lister.set([]cliproxy.Credential{claudeCred("claude-alli", "alli@sibilance.io")}, nil)
	h.reconcile(t)
	s := h.remoteState("alli@sibilance.io")
	s.lastResult, s.lastFetch, s.lastSuccess = testResult(30), time.Now(), true
	labels := map[string]string{"account": "alli@sibilance.io"}

	check := func(when string) {
		t.Helper()
		families := gatherCollector(t, h.mc)
		if got := gaugeWith(t, families, "llm_scrape_success", labels); got != 1 {
			t.Fatalf("success %s = %v, want 1", when, got)
		}
		if got := gaugeWith(t, families, "llm_scrape_fresh", labels); got != 1 {
			t.Fatalf("fresh %s = %v, want 1", when, got)
		}
	}
	check("after a listing")

	h.lister.set(nil, errors.New("proxy down"))
	if err := h.mc.reconcile(context.Background()); err == nil {
		t.Fatal("reconcile hid the listing failure")
	}
	if got := h.remoteNames(); len(got) != 1 {
		t.Fatalf("failed listing changed the states: %v", got)
	}
	if halted(s) || h.startedNames() != "claude-alli" {
		t.Fatal("a failed listing started or halted a state")
	}
	check("after a failed listing")
}

// --- one reading per account ---

func staleState(id, account string, res *provider.FetchResult, success bool) *providerState {
	s := freshState(id, account, res)
	s.lastFetch = time.Now().Add(-2 * time.Hour)
	s.lastSuccess = success
	return s
}

// readAt sets when the state's data was true, relative to now.
func readAt(s *providerState, ago time.Duration) *providerState {
	s.lastFetch = time.Now().Add(-ago)
	return s
}

func TestCollectEmitsOneReadingPerAccount(t *testing.T) {
	const account = "dprice@gmail.com"
	sameInstant := time.Now().Add(-10 * time.Minute)
	tied := func(res *provider.FetchResult) *providerState {
		s := freshState("claude", account, res)
		s.lastFetch = sameInstant
		return s
	}
	neverRead := func() *providerState {
		s := staleState("claude", account, nil, false)
		s.lastFetch = time.Time{}
		return s
	}
	for _, tt := range []struct {
		name     string
		local    *providerState
		remote   *providerState
		wantUtil float64 // checked when the winner is fresh
		winner   string  // "local" or "remote"
	}{
		{"newer fresh remote beats an older fresh local",
			readAt(freshState("claude", account, testResult(6)), 20*time.Minute),
			readAt(freshState("claude", account, testResult(50)), time.Minute), 0.5, "remote"},
		{"newer fresh local beats an older fresh remote",
			readAt(freshState("claude", account, testResult(6)), time.Minute),
			readAt(freshState("claude", account, testResult(50)), 20*time.Minute), 0.06, "local"},
		{"a fresh reading beats a stale one",
			readAt(staleState("claude", account, testResult(6), true), time.Minute+2*time.Hour),
			readAt(freshState("claude", account, testResult(50)), 30*time.Minute), 0.5, "remote"},
		{"equal readings keep the local state",
			tied(testResult(6)), tied(testResult(50)), 0.06, "local"},
		{"both stale: the newer read",
			readAt(staleState("claude", account, testResult(6), true), 3*time.Hour),
			readAt(staleState("claude", account, testResult(50), false), 2*time.Hour), 0, "remote"},
		{"both stale: the newer read, local",
			readAt(staleState("claude", account, testResult(6), true), 2*time.Hour),
			readAt(staleState("claude", account, testResult(50), false), 3*time.Hour), 0, "local"},
		{"a local that never succeeded loses to a stale remote read",
			neverRead(), readAt(staleState("claude", account, testResult(50), true), 2*time.Hour), 0, "remote"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mc := newMultiCollector()
			mc.local = []*providerState{tt.local}
			mc.remote[stateKey{"claude", account}] = tt.remote
			mc.remote[stateKey{"claude", "alli@sibilance.io"}] = freshState("claude", "alli@sibilance.io", testResult(20))

			win := tt.local
			if tt.winner == "remote" {
				win = tt.remote
			}
			families := gatherCollector(t, mc) // fails the test if Gather errors
			labels := map[string]string{"account": account}
			wantSuccess, wantFresh := 0.0, 0.0
			if win.lastSuccess {
				wantSuccess = 1
			}
			if win.fresh(time.Now()) {
				wantFresh = 1
				if got := gaugeWith(t, families, "llm_quota_utilization_ratio", labels); got != tt.wantUtil {
					t.Errorf("utilization = %v, want %v", got, tt.wantUtil)
				}
			}
			if got := gaugeWith(t, families, "llm_scrape_success", labels); got != wantSuccess {
				t.Errorf("success = %v, want %v", got, wantSuccess)
			}
			if got := gaugeWith(t, families, "llm_scrape_fresh", labels); got != wantFresh {
				t.Errorf("fresh = %v, want %v", got, wantFresh)
			}
			if !win.lastFetch.IsZero() {
				if got := gaugeWith(t, families, "llm_scrape_timestamp_seconds", labels); got != float64(win.lastFetch.Unix()) {
					t.Errorf("timestamp = %v, want the %s state's %d", got, tt.winner, win.lastFetch.Unix())
				}
			}
			if got := gaugeWith(t, families, "llm_quota_utilization_ratio", map[string]string{"account": "alli@sibilance.io"}); got != 0.2 {
				t.Errorf("alli utilization = %v, want 0.2", got)
			}
			if n := len(families["llm_scrape_success"].Metric); n != 2 {
				t.Errorf("%d llm_scrape_success series, want 2", n)
			}
		})
	}
}

// A state with quota series to show (a cooldown) beats one with none, however
// recent the other read.
func TestCollectPrefersCooldownReadingOverStaleOne(t *testing.T) {
	now := time.Now()
	cool := cooldownState(nil, now.Add(30*time.Hour), now.Add(-time.Minute))
	readAt(cool, 3*time.Hour)
	stale := readAt(staleState("claude", "alli@sibilance.io", testResult(6), true), 2*time.Hour)

	mc := newMultiCollector()
	mc.local = []*providerState{stale}
	mc.remote[stateKey{"claude", "alli@sibilance.io"}] = cool
	families := gatherCollector(t, mc)
	if got := gaugeWith(t, families, "llm_quota_utilization_ratio", map[string]string{"category": "Weekly"}); got != 1 {
		t.Fatalf("Weekly = %v, want the cooldown's 1", got)
	}
	if n := len(families["llm_scrape_success"].Metric); n != 1 {
		t.Fatalf("%d series, want 1", n)
	}
}

// The newest fresh reading wins across any number of states.
func TestCollectOneReadingAcrossSeveralStates(t *testing.T) {
	mc := newMultiCollector()
	mc.local = []*providerState{
		staleState("claude", "dprice@gmail.com", testResult(1), false),
		readAt(freshState("claude", "dprice@gmail.com", testResult(2)), 5*time.Minute),
		readAt(freshState("claude", "dprice@gmail.com", testResult(3)), 10*time.Minute),
	}
	families := gatherCollector(t, mc)
	if got := gaugeValue(t, families, "llm_quota_utilization_ratio"); got != 0.02 {
		t.Fatalf("utilization = %v, want the newest fresh reading's 0.02", got)
	}
	if n := len(families["llm_scrape_success"].Metric); n != 1 {
		t.Fatalf("%d series, want 1", n)
	}
}

// A window that reset since the reading reads 0, unpaced, until the next read.
func TestCollectRolledOverWindowReadsZero(t *testing.T) {
	now := time.Now()
	res := &provider.FetchResult{Categories: []parse.Category{
		claudeCategory("five_hour", "Session", 100, now.Add(-5*time.Minute), 5*3600),
		claudeCategory("seven_day", "Weekly", 40, now.Add(24*time.Hour), 7*24*3600),
	}}
	families := gatherState(t, freshState("claude", "dprice@gmail.com", res))
	if got := gaugeWith(t, families, "llm_quota_utilization_ratio", map[string]string{"category": "Session"}); got != 0 {
		t.Errorf("rolled-over Session = %v, want 0", got)
	}
	if got := gaugeWith(t, families, "llm_quota_utilization_ratio", map[string]string{"category": "Weekly"}); got != 0.4 {
		t.Errorf("Weekly = %v, want 0.4", got)
	}
	for _, name := range []string{"llm_quota_glide_ratio", "llm_quota_headroom_ratio", "llm_quota_sleep_recovery_ratio"} {
		if got := gaugeWith(t, families, name, map[string]string{"category": "Session"}); got != 0 {
			t.Errorf("rolled-over Session %s = %v, want 0", name, got)
		}
	}
	for _, m := range families["llm_quota_reset_timestamp_seconds"].Metric {
		for _, l := range m.Label {
			if l.GetName() == "category" && l.GetValue() == "Session" {
				t.Error("rolled-over Session still has a reset timestamp")
			}
		}
	}
}

// --- quota cooldown ---

// cooldownState is a remote state whose own read is stale, for a credential
// the proxy holds in a quota cooldown until `until`, last listed at listedAt,
// which is also when it first saw that cooldown.
func cooldownState(last *provider.FetchResult, until, listedAt time.Time) *providerState {
	s := staleState("claude", "alli@sibilance.io", last, true)
	s.remote = true
	s.cooldown = claudeCooldownResult
	s.credential = cliproxy.Credential{QuotaCooldownUntil: until}
	s.listedAt = listedAt
	s.cooldownSince = listedAt
	return s
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func claudeCategory(key, name string, util float64, resets time.Time, window int) parse.Category {
	return parse.Category{Key: key, Name: name, Utilization: util, ResetsAt: rfc3339(resets), WindowSeconds: window}
}

func categoryNames(families map[string]*dto.MetricFamily) []string {
	var names []string
	for _, m := range families["llm_quota_utilization_ratio"].GetMetric() {
		for _, l := range m.Label {
			if l.GetName() == "category" {
				names = append(names, l.GetValue())
			}
		}
	}
	sort.Strings(names)
	return names
}

func TestCooldownReadsMatchingWindowAsUsedUp(t *testing.T) {
	now := time.Now()
	until := now.Add(30 * time.Hour)
	listedAt := now.Add(-10 * time.Minute).Truncate(time.Second)
	last := &provider.FetchResult{
		Plan: "Ultra",
		Categories: []parse.Category{
			claudeCategory("five_hour", "Session", 40, now.Add(time.Hour), 5*3600),
			claudeCategory("seven_day", "Weekly", 93, until.Add(-5*time.Minute), 7*24*3600),
		},
		Extra:   &parse.ExtraUsage{Utilization: 50, UsedCredits: 100, MonthlyLimit: 200},
		Credits: fullResult().Credits,
	}
	s := cooldownState(last, until, listedAt)
	labels := map[string]string{"provider": "claude", "account": "alli@sibilance.io"}

	families := gatherState(t, s)
	weekly := map[string]string{"account": "alli@sibilance.io", "category": "Weekly"}
	if got := gaugeWith(t, families, "llm_quota_utilization_ratio", weekly); got != 1 {
		t.Errorf("Weekly = %v, want 1", got)
	}
	if got := gaugeWith(t, families, "llm_quota_reset_timestamp_seconds", weekly); got != float64(until.Unix()) {
		t.Errorf("Weekly reset = %v, want the cooldown's end %d", got, until.Unix())
	}
	if got := strings.Join(categoryNames(families), ","); got != "Weekly" {
		t.Errorf("categories = %s, want only the window that matches the cooldown", got)
	}
	// Freshness and timestamp stay the state's own: the stale read stays visible.
	if got := gaugeWith(t, families, "llm_scrape_fresh", labels); got != 0 {
		t.Errorf("fresh = %v, want 0", got)
	}
	if got := gaugeWith(t, families, "llm_scrape_timestamp_seconds", labels); got != float64(s.lastFetch.Unix()) {
		t.Errorf("timestamp = %v, want the last read's %d", got, s.lastFetch.Unix())
	}
	if got := gaugeWith(t, families, "llm_scrape_success", labels); got != 1 {
		t.Errorf("success = %v, want the read's own 1", got)
	}
	if got := gaugeWith(t, families, "llm_plan_info", map[string]string{"plan": "Ultra"}); got != 1 {
		t.Errorf("plan info = %v, want the last plan kept", got)
	}
	for _, name := range []string{"llm_extra_utilization_ratio", "llm_credit_limit_dollars"} {
		if _, ok := families[name]; ok {
			t.Errorf("a cooldown reading emitted %s", name)
		}
	}

	// A failed read does not change what the cooldown says, nor the success.
	s.lastSuccess = false
	families = gatherState(t, s)
	if got := gaugeWith(t, families, "llm_scrape_success", labels); got != 0 {
		t.Errorf("success = %v, want the read's own 0", got)
	}
	if got := gaugeWith(t, families, "llm_quota_utilization_ratio", weekly); got != 1 {
		t.Errorf("Weekly = %v, want 1", got)
	}
}

func TestCooldownWithoutMatchingWindow(t *testing.T) {
	now := time.Now()
	last := &provider.FetchResult{Categories: []parse.Category{
		claudeCategory("five_hour", "Session", 40, now.Add(time.Hour), 5*3600),
	}}
	for _, tt := range []struct {
		name  string
		last  *provider.FetchResult
		until time.Duration
		want  string
	}{
		{"weekly when more than 5h out", last, 30 * time.Hour, "Weekly"},
		{"session when 5h or less out", last, 3 * time.Hour, "Session"},
		{"weekly with no earlier read", nil, 30 * time.Hour, "Weekly"},
		{"session with no earlier read", nil, 3 * time.Hour, "Session"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			until := now.Add(tt.until)
			families := gatherState(t, cooldownState(tt.last, until, now.Add(-time.Minute)))
			if got := strings.Join(categoryNames(families), ","); got != tt.want {
				t.Fatalf("categories = %s, want %s", got, tt.want)
			}
			if got := gaugeWith(t, families, "llm_quota_utilization_ratio", map[string]string{"category": tt.want}); got != 1 {
				t.Errorf("%s = %v, want 1", tt.want, got)
			}
			if got := gaugeWith(t, families, "llm_quota_reset_timestamp_seconds", map[string]string{"category": tt.want}); got != float64(until.Unix()) {
				t.Errorf("reset = %v, want the cooldown's end %d", got, until.Unix())
			}
		})
	}
}

// What the cooldown was is decided by its whole length when first seen, so a
// weekly limit does not turn into a session as its end comes near.
func TestCooldownKindKeptAsTheEndComesNear(t *testing.T) {
	now := time.Now()
	until := now.Add(4 * time.Hour)
	s := cooldownState(nil, until, now.Add(-time.Minute))
	s.cooldownSince = until.Add(-30 * time.Hour)
	families := gatherState(t, s)
	if got := strings.Join(categoryNames(families), ","); got != "Weekly" {
		t.Fatalf("categories = %s with 4h left of a cooldown first seen 30h before its end, want Weekly", got)
	}
}

func TestSetCredentialTracksWhenCooldownWasFirstSeen(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	s := newRemoteState(provider.Provider{ID: "claude"}, claudeCred("c", "alli@sibilance.io"), time.Minute, time.Hour)
	if !s.cooldownSince.Equal(s.listedAt) {
		t.Fatalf("a new state first saw its credential at %s, listed at %s", s.cooldownSince, s.listedAt)
	}

	cred := claudeCred("c", "alli@sibilance.io")
	cred.QuotaCooldownUntil = t0.Add(30 * time.Hour)
	s.setCredential(cred, t0)
	if !s.cooldownSince.Equal(t0) {
		t.Fatalf("cooldownSince = %s, want the listing that showed the new end, %s", s.cooldownSince, t0)
	}

	again := cred
	again.QuotaCooldownUntil = cred.QuotaCooldownUntil.In(time.FixedZone("x", 3600)) // the same instant
	s.setCredential(again, t0.Add(5*time.Minute))
	if !s.cooldownSince.Equal(t0) {
		t.Fatalf("cooldownSince = %s after the same end again, want %s", s.cooldownSince, t0)
	}

	moved := cred
	moved.QuotaCooldownUntil = t0.Add(2 * time.Hour)
	s.setCredential(moved, t0.Add(10*time.Minute))
	if !s.cooldownSince.Equal(t0.Add(10 * time.Minute)) {
		t.Fatalf("cooldownSince = %s after a new end, want the new listing", s.cooldownSince)
	}
}

func TestCooldownNotShownWhenStale(t *testing.T) {
	now := time.Now()
	last := testResult(40)
	fetched := now.Add(-2 * time.Hour)
	for _, tt := range []struct {
		name  string
		state *providerState
	}{
		{"cooldown ended", cooldownState(last, now.Add(-time.Minute), now.Add(-time.Minute))},
		{"listing older than max_age", cooldownState(last, now.Add(time.Hour), now.Add(-76*time.Minute))},
		{"never listed", cooldownState(last, now.Add(time.Hour), time.Time{})},
		{"state without a cooldown reading", func() *providerState {
			s := cooldownState(last, now.Add(time.Hour), now)
			s.cooldown = nil
			return s
		}()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.state.lastFetch = fetched
			families := gatherState(t, tt.state)
			labels := map[string]string{"account": "alli@sibilance.io"}
			if got := gaugeWith(t, families, "llm_scrape_fresh", labels); got != 0 {
				t.Errorf("fresh = %v, want 0", got)
			}
			if got := gaugeWith(t, families, "llm_scrape_timestamp_seconds", labels); got != float64(fetched.Unix()) {
				t.Errorf("timestamp = %v, want the last read's %d", got, fetched.Unix())
			}
			assertNoUsageMetrics(t, families)
			if _, ok := families["llm_plan_info"]; ok {
				t.Error("a stale reading emitted the plan")
			}
		})
	}
}

func TestFreshReadBeatsCooldown(t *testing.T) {
	now := time.Now()
	s := cooldownState(testResult(20), now.Add(30*time.Hour), now.Add(-time.Minute))
	s.lastFetch = now.Add(-time.Minute)
	families := gatherState(t, s)
	labels := map[string]string{"account": "alli@sibilance.io"}
	if got := gaugeWith(t, families, "llm_quota_utilization_ratio", labels); got != 0.2 {
		t.Errorf("utilization = %v, want the read's 0.2", got)
	}
	if got := gaugeWith(t, families, "llm_scrape_fresh", labels); got != 1 {
		t.Errorf("fresh = %v, want 1", got)
	}
	if got := gaugeWith(t, families, "llm_scrape_timestamp_seconds", labels); got != float64(s.lastFetch.Unix()) {
		t.Errorf("timestamp = %v, want the read's %d", got, s.lastFetch.Unix())
	}
}

func TestClaudeCooldownResult(t *testing.T) {
	since := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	until := since.Add(24 * time.Hour)
	week := 7 * 24 * 3600
	last := &provider.FetchResult{
		Plan: "Max",
		Categories: []parse.Category{
			claudeCategory("seven_day", "Weekly", 99, until, week),
			claudeCategory("weekly_scoped_fable", "Fable", 99, until, week),
			claudeCategory("seven_day_opus", "Opus", 99, until, week),
			claudeCategory("five_hour", "Session", 100, since.Add(time.Hour), 5*3600),
			{Key: "odd", Name: "Odd", Utilization: 5, ResetsAt: "soon", WindowSeconds: week},
		},
		Extra:   &parse.ExtraUsage{MonthlyLimit: 1},
		Credits: fullResult().Credits,
	}

	got := claudeCooldownResult(last, until.Add(-3*time.Minute), since)
	if len(got.Categories) != 1 || got.Categories[0].Key != "seven_day" {
		t.Fatalf("categories = %#v, want the account-wide Weekly only, never a scoped limit", got.Categories)
	}
	if c := got.Categories[0]; c.Utilization != 100 || c.ResetsAt != rfc3339(until.Add(-3*time.Minute)) {
		t.Errorf("Weekly = %#v, want 100 resetting at the cooldown's end", c)
	}
	if got.Plan != "Max" || got.Extra != nil || got.Credits != nil {
		t.Errorf("plan %q, extra %v, credits %v; want the plan only", got.Plan, got.Extra, got.Credits)
	}
	if last.Categories[0].Utilization != 99 || last.Categories[0].ResetsAt != rfc3339(until) {
		t.Error("the earlier read was modified")
	}

	// A reset within ten minutes of the end, either side, is the same window.
	for _, tt := range []struct {
		offset time.Duration
		match  bool
	}{{-10 * time.Minute, true}, {10 * time.Minute, true}, {-11 * time.Minute, false}, {11 * time.Minute, false}} {
		one := &provider.FetchResult{Categories: []parse.Category{claudeCategory("seven_day", "Weekly", 50, until.Add(tt.offset), week)}}
		got := claudeCooldownResult(one, until, since)
		if matched := got.Categories[0].Utilization == 100 && got.Categories[0].Key == "seven_day" && got.Categories[0].WindowSeconds == week; !matched {
			t.Errorf("offset %s: got %#v", tt.offset, got.Categories)
		}
	}

	// The fallback window follows the cooldown's whole length: more than 5h is weekly.
	for _, tt := range []struct {
		length time.Duration
		want   parse.Category
	}{
		{5 * time.Hour, parse.Category{Key: "five_hour", Name: "Session", WindowSeconds: 5 * 3600}},
		{5*time.Hour + time.Second, parse.Category{Key: "seven_day", Name: "Weekly", WindowSeconds: week}},
	} {
		end := since.Add(tt.length)
		tt.want.Utilization, tt.want.ResetsAt = 100, rfc3339(end)
		got := claudeCooldownResult(nil, end, since)
		if len(got.Categories) != 1 || got.Categories[0] != tt.want || got.Plan != "" {
			t.Errorf("length %s: got %#v, want %#v", tt.length, got, tt.want)
		}
	}
}

func TestPlanRemoteSkipsCredentialWithoutAuthIndex(t *testing.T) {
	noIndex := claudeCred("c-none", "none@example.com")
	noIndex.AuthIndex = ""
	blank := claudeCred("c-blank", "blank@example.com")
	blank.AuthIndex = "  "
	plan := planRemote([]cliproxy.Credential{noIndex, blank, claudeCred("c-ok", "ok@example.com")}, nil, claudeOnly)
	if len(plan) != 1 {
		t.Fatalf("plan = %v, want only the credential with an auth index", plan)
	}
}
