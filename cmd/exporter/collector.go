package main

import (
	"errors"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alliprice/headroom/internal/cliproxy"
	"github.com/alliprice/headroom/internal/parse"
	"github.com/alliprice/headroom/internal/provider"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	quotaLabels  = []string{"provider", "account", "category"}
	scrapeLabels = []string{"provider", "account"}
	creditLabels = []string{"provider", "account", "credit"}
	planLabels   = []string{"provider", "account", "plan"}

	descUtilization = prometheus.NewDesc(
		"llm_quota_utilization_ratio",
		"Current quota utilization (0.0-1.0)",
		quotaLabels, nil,
	)
	descGlide = prometheus.NewDesc(
		"llm_quota_glide_ratio",
		"Expected pacing through quota window (0.0-1.0)",
		quotaLabels, nil,
	)
	descHeadroom = prometheus.NewDesc(
		"llm_quota_headroom_ratio",
		"Fraction of usage ahead of even pacing. Positive: burning too fast, slow down. Negative: under pace, room to use more.",
		quotaLabels, nil,
	)
	descResetTimestamp = prometheus.NewDesc(
		"llm_quota_reset_timestamp_seconds",
		"Unix timestamp when quota resets",
		quotaLabels, nil,
	)
	descWindowSeconds = prometheus.NewDesc(
		"llm_quota_window_seconds",
		"Duration of the quota window in seconds",
		quotaLabels, nil,
	)
	descExtraUtilization = prometheus.NewDesc(
		"llm_extra_utilization_ratio",
		"Monthly extra usage utilization (0.0-1.0)",
		scrapeLabels, nil,
	)
	descExtraGlide = prometheus.NewDesc(
		"llm_extra_glide_ratio",
		"Monthly pacing through calendar month (0.0-1.0)",
		scrapeLabels, nil,
	)
	descExtraUsed = prometheus.NewDesc(
		"llm_extra_used_dollars",
		"Extra usage dollars spent this month",
		scrapeLabels, nil,
	)
	descExtraLimit = prometheus.NewDesc(
		"llm_extra_limit_dollars",
		"Extra usage monthly limit in dollars",
		scrapeLabels, nil,
	)
	descGlideHours = prometheus.NewDesc(
		"llm_quota_glide_hours",
		"Hours into the quota window if usage were perfectly even across the full window",
		quotaLabels, nil,
	)
	descHeadroomHours = prometheus.NewDesc(
		"llm_quota_headroom_hours",
		"Hours of usage ahead of even pacing. Positive: burning too fast, slow down. Negative: under pace, room to use more.",
		quotaLabels, nil,
	)
	descSleepRecovery = prometheus.NewDesc(
		"llm_quota_sleep_recovery_ratio",
		"Fraction of quota window recoverable through remaining sleep periods",
		quotaLabels, nil,
	)
	descAdjustedHeadroom = prometheus.NewDesc(
		"llm_quota_adjusted_headroom_ratio",
		"Headroom after subtracting sleep recovery. Positive: over pace even accounting for sleep.",
		quotaLabels, nil,
	)
	descCreditLimit = prometheus.NewDesc(
		"llm_credit_limit_dollars",
		"Dollar allowance granted by a fixed credit",
		creditLabels, nil,
	)
	descCreditUsed = prometheus.NewDesc(
		"llm_credit_used_dollars",
		"Dollars spent from a fixed credit",
		creditLabels, nil,
	)
	descCreditRemaining = prometheus.NewDesc(
		"llm_credit_remaining_dollars",
		"Dollars left in a fixed credit",
		creditLabels, nil,
	)
	descCreditExpiry = prometheus.NewDesc(
		"llm_credit_expiry_timestamp_seconds",
		"Unix timestamp when a fixed credit expires",
		creditLabels, nil,
	)
	descScrapeSuccess = prometheus.NewDesc(
		"llm_scrape_success",
		"Whether the latest completed provider acquisition attempt succeeded (1=yes, 0=no)",
		scrapeLabels, nil,
	)
	descScrapeFresh = prometheus.NewDesc(
		"llm_scrape_fresh",
		"Whether cached provider data is within its maximum age (1=yes, 0=no)",
		scrapeLabels, nil,
	)
	descScrapeTimestamp = prometheus.NewDesc(
		"llm_scrape_timestamp_seconds",
		"Unix timestamp of last successful provider fetch",
		scrapeLabels, nil,
	)

	descPlanInfo = prometheus.NewDesc(
		"llm_plan_info",
		"Subscription plan of the account (value is always 1)",
		planLabels, nil,
	)

	allDescs = []*prometheus.Desc{
		descUtilization, descGlide, descHeadroom,
		descGlideHours, descHeadroomHours,
		descSleepRecovery, descAdjustedHeadroom,
		descResetTimestamp, descWindowSeconds,
		descExtraUtilization, descExtraGlide, descExtraUsed, descExtraLimit,
		descCreditLimit, descCreditUsed, descCreditRemaining, descCreditExpiry,
		descPlanInfo,
		descScrapeSuccess, descScrapeFresh, descScrapeTimestamp,
	}
)

// unknownAccount labels a state whose account could not be resolved. The
// label is never empty, so a series never loses its place in a dashboard.
const unknownAccount = "unknown"

// accountLabel normalizes an email into the account label.
func accountLabel(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return unknownAccount
	}
	return email
}

// stateKey identifies one poller: one provider for one account.
type stateKey struct {
	provider string
	account  string
}

func (k stateKey) String() string { return k.provider + " " + k.account }

var errUnavailable = errors.New("provider not available")

// nextDelay is how long a poller waits after an attempt: its interval, or
// longer when the server named a Retry-After.
func nextDelay(interval time.Duration, err error) time.Duration {
	if wait, ok := provider.RetryAfter(err); ok && wait > interval {
		return wait
	}
	return interval
}

// providerState polls one provider for one account and holds its last
// successful result.
type providerState struct {
	prov     provider.Provider
	interval time.Duration
	maxAge   time.Duration

	// identity, for a local login, names the account it is using. It is read
	// again before every poll, since the person can log in as someone else.
	identity func() string

	// remote marks a state that reads an account through a credential
	// CLIProxyAPI holds. It polls like a local one; each credential listing
	// only hands it the proxy's current view of that credential.
	remote bool

	// cooldown, when set, stands in for the usage of a stale state whose
	// credential the proxy holds in a quota cooldown. It gets the last result
	// (nil when there is none), the cooldown's end, and the listing time at
	// which the state first saw that end.
	cooldown func(last *provider.FetchResult, until, since time.Time) *provider.FetchResult

	mu         sync.RWMutex
	account    string
	credential cliproxy.Credential // remote only, replaced on every listing
	listedAt   time.Time           // remote only, when the latest listing was read
	// cooldownSince is the listing time at which the credential's current
	// QuotaCooldownUntil was first seen.
	cooldownSince time.Time
	lastResult    *provider.FetchResult
	lastFetch     time.Time // when the cached data was true
	lastSuccess   bool

	stop     chan struct{}
	stopOnce sync.Once
}

func newLocalState(p provider.Provider, identity func() string, interval, maxAge time.Duration) *providerState {
	s := &providerState{
		prov:     p,
		interval: interval,
		maxAge:   maxAge,
		identity: identity,
		account:  unknownAccount,
		stop:     make(chan struct{}),
	}
	if identity != nil {
		s.account = accountLabel(identity())
	}
	return s
}

func newRemoteState(p provider.Provider, cred cliproxy.Credential, interval, maxAge time.Duration) *providerState {
	s := &providerState{
		prov:       p,
		interval:   interval,
		maxAge:     maxAge,
		remote:     true,
		credential: cred,
		account:    accountLabel(cred.Email),
		stop:       make(chan struct{}),
	}
	s.listedAt = time.Now()
	s.cooldownSince = s.listedAt
	return s
}

// currentCredential returns the credential from the latest listing.
func (s *providerState) currentCredential() cliproxy.Credential {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.credential
}

// setCredential records the proxy's current view of the credential, read at
// listedAt, and returns the time of the listing it replaces. A cooldown end it
// has not seen before is first seen at listedAt.
func (s *providerState) setCredential(cred cliproxy.Credential, listedAt time.Time) (previous time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous = s.listedAt
	if !cred.QuotaCooldownUntil.Equal(s.credential.QuotaCooldownUntil) {
		s.cooldownSince = listedAt
	}
	s.credential, s.listedAt = cred, listedAt
	return previous
}

func (s *providerState) key() stateKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return stateKey{provider: s.prov.ID, account: accountLabel(s.account)}
}

// logName names the state in log lines. Emails are not secret; tokens and
// keys never reach here.
func (s *providerState) logName() string {
	name := s.key().String()
	if s.remote {
		name += " via cliproxy"
	}
	return name
}

func (s *providerState) run() {
	for {
		select {
		case <-s.stop:
			return
		default:
		}

		err := s.fetch()
		delay := nextDelay(s.interval, err)
		s.logWait(err, delay)

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-s.stop:
			timer.Stop()
			return
		}
	}
}

// logWait records every Retry-After an attempt received, whether or not it
// pushed the next poll out, and every 429 that came without one.
func (s *providerState) logWait(err error, delay time.Duration) {
	wait, hasWait := provider.RetryAfter(err)
	limited := provider.RateLimited(err)
	switch {
	case hasWait && limited:
		log.Printf("[%s] rate limited; server asked to wait %s; next poll in %s", s.logName(), wait, delay)
	case hasWait:
		log.Printf("[%s] server asked to wait %s; next poll in %s", s.logName(), wait, delay)
	case limited:
		log.Printf("[%s] rate limited; no Retry-After; next poll in %s", s.logName(), delay)
	}
}

// halt stops the polling loop. It is safe to call more than once.
func (s *providerState) halt() {
	s.stopOnce.Do(func() {
		if s.stop != nil {
			close(s.stop)
		}
	})
}

// checkIdentity re-reads a local login's account. A different account means
// the cached result describes someone else, so it is dropped.
func (s *providerState) checkIdentity() {
	if s.identity == nil {
		return
	}
	account := accountLabel(s.identity())

	s.mu.Lock()
	previous := s.account
	changed := account != accountLabel(previous)
	if changed {
		s.account = account
		s.lastResult = nil
		s.lastFetch = time.Time{}
		s.lastSuccess = false
	}
	s.mu.Unlock()

	if changed {
		log.Printf("[%s] login changed from %s; cache dropped", s.logName(), accountLabel(previous))
	}
}

func (s *providerState) fetch() error {
	s.checkIdentity()

	available := s.prov.Probe == nil || s.prov.Probe()
	if !available {
		s.mu.Lock()
		s.lastSuccess = false
		s.mu.Unlock()
		log.Printf("[%s] provider not available, skipping", s.logName())
		return errUnavailable
	}

	result, _, err := s.prov.Fetch()
	if err != nil {
		s.mu.Lock()
		s.lastSuccess = false
		s.mu.Unlock()
		log.Printf("[%s] fetch error: %v", s.logName(), err)
		return err
	}
	if result == nil {
		result = &provider.FetchResult{}
	}

	s.mu.Lock()
	s.lastResult = result
	s.lastFetch = time.Now()
	s.lastSuccess = true
	s.mu.Unlock()

	extra := ""
	if result.Extra != nil {
		extra = " + extra usage"
	}
	plan := ""
	if result.Plan != "" {
		plan = ", plan " + result.Plan
	}
	log.Printf("[%s] fetched %d categories, %d credits%s%s", s.logName(), len(result.Categories), len(result.Credits), extra, plan)
	return nil
}

func (s *providerState) fresh(now time.Time) bool {
	if s.lastResult == nil || s.lastFetch.IsZero() || s.maxAge <= 0 {
		return false
	}
	return now.Sub(s.lastFetch) <= s.maxAge
}

// reading is what the state's quota series report at now: its own cached
// result while that is fresh, else, for a state whose credential the proxy
// holds in a quota cooldown, as confirmed by a listing no older than max_age,
// the account used up until the cooldown ends, else nothing. fresh is always
// the state's own: a cooldown reading never makes stale data fresh. The
// caller holds s.mu.
func (s *providerState) reading(now time.Time) (res *provider.FetchResult, fresh bool) {
	if s.fresh(now) {
		return s.lastResult, true
	}
	if until := s.credential.QuotaCooldownUntil; s.cooldown != nil && until.After(now) &&
		!s.listedAt.IsZero() && now.Sub(s.listedAt) <= s.maxAge {
		return s.cooldown(s.lastResult, until, s.cooldownSince), false
	}
	return nil, false
}

// stateSnapshot is one state's output, taken under its lock at one instant.
type stateSnapshot struct {
	key     stateKey
	success bool
	res     *provider.FetchResult // what the quota series report; nil for none
	at      time.Time             // when the state's own data was true
	fresh   bool
}

func (s *providerState) snapshot(now time.Time) stateSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	res, fresh := s.reading(now)
	return stateSnapshot{
		key:     stateKey{provider: s.prov.ID, account: accountLabel(s.account)},
		success: s.lastSuccess,
		res:     res,
		at:      s.lastFetch,
		fresh:   fresh,
	}
}

// betterThan reports whether snap should be emitted instead of other for one
// account: a fresh reading beats one that is not, a reading with quota series
// (a cooldown) beats one without, and then the newest successful read wins.
// Ties keep other, the earlier state.
func (snap stateSnapshot) betterThan(other stateSnapshot) bool {
	rank := func(x stateSnapshot) int {
		switch {
		case x.fresh:
			return 2
		case x.res != nil:
			return 1
		}
		return 0
	}
	if r, o := rank(snap), rank(other); r != o {
		return r > o
	}
	return snap.at.After(other.at)
}

// emit sends the snapshot's series. A window whose reset time has passed by
// now has reset since the reading, and the end of the next one is not known,
// so it reads 0 with no pacing.
func (snap stateSnapshot) emit(ch chan<- prometheus.Metric, now time.Time) {
	pid, account := snap.key.provider, snap.key.account

	success := 0.0
	if snap.success {
		success = 1.0
	}
	ch <- prometheus.MustNewConstMetric(descScrapeSuccess, prometheus.GaugeValue, success, pid, account)

	freshness := 0.0
	if snap.fresh {
		freshness = 1.0
	}
	ch <- prometheus.MustNewConstMetric(descScrapeFresh, prometheus.GaugeValue, freshness, pid, account)

	if !snap.at.IsZero() {
		ch <- prometheus.MustNewConstMetric(descScrapeTimestamp, prometheus.GaugeValue, float64(snap.at.Unix()), pid, account)
	}

	if snap.res == nil {
		return
	}
	result := snap.res

	if result.Plan != "" {
		ch <- prometheus.MustNewConstMetric(descPlanInfo, prometheus.GaugeValue, 1, pid, account, result.Plan)
	}

	// Names are labels, and one repeated label value would fail the Gather
	// for every provider, so a repeat is dropped.
	categories := make(map[string]bool, len(result.Categories))
	for _, cat := range result.Categories {
		if categories[cat.Name] {
			continue
		}
		categories[cat.Name] = true

		if t, err := time.Parse(time.RFC3339, cat.ResetsAt); err == nil && !t.After(now) {
			cat.Utilization, cat.ResetsAt = 0, ""
		}

		usage := cat.Utilization / 100.0
		glide := parse.CalcGlideSlope(cat.ResetsAt, cat.WindowSeconds) / 100.0
		headroom := usage - glide
		windowHours := float64(cat.WindowSeconds) / 3600.0
		labels := []string{pid, account, cat.Name}

		ch <- prometheus.MustNewConstMetric(descUtilization, prometheus.GaugeValue, usage, labels...)
		ch <- prometheus.MustNewConstMetric(descGlide, prometheus.GaugeValue, glide, labels...)
		ch <- prometheus.MustNewConstMetric(descHeadroom, prometheus.GaugeValue, headroom, labels...)
		ch <- prometheus.MustNewConstMetric(descGlideHours, prometheus.GaugeValue, glide*windowHours, labels...)
		ch <- prometheus.MustNewConstMetric(descHeadroomHours, prometheus.GaugeValue, headroom*windowHours, labels...)
		sleepRecovery := parse.CalcSleepRecoveryPct(cat.ResetsAt, cat.WindowSeconds) / 100.0
		adjustedHeadroom := headroom - sleepRecovery
		ch <- prometheus.MustNewConstMetric(descSleepRecovery, prometheus.GaugeValue, sleepRecovery, labels...)
		ch <- prometheus.MustNewConstMetric(descAdjustedHeadroom, prometheus.GaugeValue, adjustedHeadroom, labels...)
		ch <- prometheus.MustNewConstMetric(descWindowSeconds, prometheus.GaugeValue, float64(cat.WindowSeconds), labels...)

		if cat.ResetsAt != "" {
			t, err := time.Parse(time.RFC3339, cat.ResetsAt)
			if err == nil {
				ch <- prometheus.MustNewConstMetric(descResetTimestamp, prometheus.GaugeValue, float64(t.Unix()), labels...)
			}
		}
	}

	if extra := result.Extra; extra != nil {
		ch <- prometheus.MustNewConstMetric(descExtraUtilization, prometheus.GaugeValue, extra.Utilization/100.0, pid, account)
		ch <- prometheus.MustNewConstMetric(descExtraGlide, prometheus.GaugeValue, parse.CalcMonthGlide()/100.0, pid, account)
		ch <- prometheus.MustNewConstMetric(descExtraUsed, prometheus.GaugeValue, extra.UsedCredits/100.0, pid, account)
		ch <- prometheus.MustNewConstMetric(descExtraLimit, prometheus.GaugeValue, extra.MonthlyLimit/100.0, pid, account)
	}

	credits := make(map[string]bool, len(result.Credits))
	for _, credit := range result.Credits {
		if credits[credit.Name] {
			continue
		}
		credits[credit.Name] = true
		labels := []string{pid, account, credit.Name}

		ch <- prometheus.MustNewConstMetric(descCreditLimit, prometheus.GaugeValue, credit.LimitDollars, labels...)
		ch <- prometheus.MustNewConstMetric(descCreditUsed, prometheus.GaugeValue, credit.UsedDollars, labels...)
		ch <- prometheus.MustNewConstMetric(descCreditRemaining, prometheus.GaugeValue, credit.RemainingDollars, labels...)
		if credit.ExpiresAt != "" {
			if t, err := time.Parse(time.RFC3339, credit.ExpiresAt); err == nil {
				ch <- prometheus.MustNewConstMetric(descCreditExpiry, prometheus.GaugeValue, float64(t.Unix()), labels...)
			}
		}
	}
}

// multiCollector is a single prometheus.Collector over every poller: one per
// local login, plus one per proxy-held account when CLIProxyAPI is set up.
type multiCollector struct {
	mu     sync.Mutex
	local  []*providerState
	remote map[stateKey]*providerState

	// Remote polling, unset when no proxy is configured.
	proxy     credentialLister
	factories map[string]remoteFactory
	relist    time.Duration

	// startState begins a state's polling loop. Tests replace it.
	startState func(*providerState)
}

func newMultiCollector() *multiCollector {
	return &multiCollector{
		remote:     make(map[stateKey]*providerState),
		startState: func(s *providerState) { go s.run() },
	}
}

// addLocal registers a poller for a local login. identity names its account
// and may be nil when the provider cannot say.
func (mc *multiCollector) addLocal(p provider.Provider, identity func() string, interval, maxAge time.Duration) *providerState {
	s := newLocalState(p, identity, interval, maxAge)
	mc.mu.Lock()
	mc.local = append(mc.local, s)
	mc.mu.Unlock()
	return s
}

func (mc *multiCollector) start() {
	mc.mu.Lock()
	local := append([]*providerState(nil), mc.local...)
	mc.mu.Unlock()
	for _, s := range local {
		mc.startState(s)
	}
	if mc.proxy != nil {
		go mc.runReconciler()
	}
}

// states returns the local states in registration order, then the remote
// ones sorted by key, so output order is stable.
func (mc *multiCollector) states() (local, remote []*providerState) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	local = append(local, mc.local...)
	keys := make([]stateKey, 0, len(mc.remote))
	for k := range mc.remote {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].provider != keys[j].provider {
			return keys[i].provider < keys[j].provider
		}
		return keys[i].account < keys[j].account
	})
	for _, k := range keys {
		remote = append(remote, mc.remote[k])
	}
	return local, remote
}

// Describe implements prometheus.Collector.
func (mc *multiCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range allDescs {
		ch <- d
	}
}

// Collect implements prometheus.Collector. Each (provider, account) emits one
// state's series: the newest successful reading wins, a fresh one before any
// other (see betterThan). With equal readings the first state in order wins:
// local states in registration order, then remote ones sorted by key.
func (mc *multiCollector) Collect(ch chan<- prometheus.Metric) {
	local, remote := mc.states()
	now := time.Now()
	chosen := make(map[stateKey]stateSnapshot, len(local)+len(remote))
	var order []stateKey
	for _, s := range append(local, remote...) {
		snap := s.snapshot(now)
		held, ok := chosen[snap.key]
		switch {
		case !ok:
			chosen[snap.key] = snap
			order = append(order, snap.key)
		case snap.betterThan(held):
			chosen[snap.key] = snap
		}
	}
	for _, key := range order {
		chosen[key].emit(ch, now)
	}
}
