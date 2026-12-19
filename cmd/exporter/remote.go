package main

import (
	"context"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/alliprice/headroom/internal/cliproxy"
	"github.com/alliprice/headroom/internal/parse"
	"github.com/alliprice/headroom/internal/provider"
)

// reconcileTimeout bounds one credential listing.
const reconcileTimeout = 30 * time.Second

// remoteReadTimeout bounds one upstream read made through the proxy.
const remoteReadTimeout = 30 * time.Second

// credentialLister is the part of cliproxy.Client that planning needs.
type credentialLister interface {
	Credentials(ctx context.Context) ([]cliproxy.Credential, error)
}

// remoteFactory builds the state for one proxy-held credential.
type remoteFactory func(cred cliproxy.Credential) *providerState

// remoteFactories lists the providers whose proxy-held accounts can be read.
// A remote account is read upstream as its credential, through the proxy's
// api-call, on the provider's own interval and max_age: the same usage
// endpoint a local login uses, so it has the same categories, extra usage and
// credits. The proxy's own listing is read for which credentials exist and,
// for a credential it has suspended for quota, until when.
func remoteFactories(cfg config, client *cliproxy.Client) map[string]remoteFactory {
	return map[string]remoteFactory{
		"claude": func(cred cliproxy.Credential) *providerState {
			interval, maxAge, err := cfg.providerConfig("claude").durations()
			if err != nil {
				// Validated at load; the claude defaults stand in regardless.
				interval, maxAge = 20*time.Minute, 75*time.Minute
			}
			return newRemoteClaudeState(cred, client, interval, maxAge)
		},
	}
}

// newRemoteClaudeState reads a proxy-held Claude account. The token is the
// proxy's placeholder, which the proxy swaps for the credential's own.
func newRemoteClaudeState(cred cliproxy.Credential, client *cliproxy.Client, interval, maxAge time.Duration) *providerState {
	prov := provider.NewClaude(provider.ClaudeSource{
		Token: func() (string, error) { return cliproxy.TokenPlaceholder, nil },
		Client: &http.Client{
			Timeout:   remoteReadTimeout,
			Transport: client.CredentialTransport(cred.AuthIndex),
		},
		ReadPlan: true,
	})
	s := newRemoteState(prov, cred, interval, maxAge)
	s.cooldown = claudeCooldownResult
	return s
}

// claudeCooldownResult reports an account the proxy holds in a quota cooldown
// as used up until the cooldown ends. The window that is full is the
// account-wide one (five_hour or seven_day) whose reset in last falls at the
// cooldown's end, give or take ten minutes for the two clocks; it is copied at
// 100% with its reset set to the cooldown's end. A scoped limit never is: the
// proxy suspends a credential for the account's own windows. With no such
// window, the cooldown's whole length says which it was: a session window
// lasts at most five hours, so a cooldown that lasted longer than that, from
// since (the listing that first showed its end) to until, is a weekly limit.
func claudeCooldownResult(last *provider.FetchResult, until, since time.Time) *provider.FetchResult {
	end := until.UTC().Format(time.RFC3339)
	res := &provider.FetchResult{}
	if last != nil {
		res.Plan = last.Plan
		for _, cat := range last.Categories {
			if cat.Key != "five_hour" && cat.Key != "seven_day" {
				continue
			}
			resets, err := time.Parse(time.RFC3339, cat.ResetsAt)
			if err != nil || resets.Sub(until).Abs() > 10*time.Minute {
				continue
			}
			cat.Utilization = max(cat.Utilization, 100)
			cat.ResetsAt = end
			res.Categories = append(res.Categories, cat)
		}
	}
	if len(res.Categories) == 0 {
		cat := parse.Category{Key: "five_hour", Name: "Session", WindowSeconds: 5 * 3600}
		if until.Sub(since) > 5*time.Hour {
			cat = parse.Category{Key: "seven_day", Name: "Weekly", WindowSeconds: 7 * 24 * 3600}
		}
		cat.Utilization = 100
		cat.ResetsAt = end
		res.Categories = append(res.Categories, cat)
	}
	return res
}

// enableRemote turns on proxy-held account polling.
func (mc *multiCollector) enableRemote(proxy credentialLister, factories map[string]remoteFactory, relist time.Duration) {
	mc.proxy = proxy
	mc.factories = factories
	mc.relist = relist
}

func (mc *multiCollector) runReconciler() {
	mc.reconcileNow()
	ticker := time.NewTicker(mc.relist)
	defer ticker.Stop()
	for range ticker.C {
		mc.reconcileNow()
	}
}

func (mc *multiCollector) reconcileNow() {
	ctx, cancel := context.WithTimeout(context.Background(), reconcileTimeout)
	defer cancel()
	if err := mc.reconcile(ctx); err != nil {
		log.Printf("[cliproxy] listing failed, keeping %d remote accounts: %v", mc.remoteCount(), err)
	}
}

func (mc *multiCollector) remoteCount() int {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	return len(mc.remote)
}

// reconcile lists the proxy's credentials and brings the remote states in
// line with them: a new credential gets a state that starts polling, a
// credential no longer listed has its state stopped, and every state kept
// takes the proxy's current view of its credential. A failed listing leaves
// the set of states alone: a state is removed only after a listing that
// succeeded leaves it out.
func (mc *multiCollector) reconcile(ctx context.Context) error {
	creds, err := mc.proxy.Credentials(ctx)
	if err != nil {
		return err
	}
	now := time.Now()

	type kept struct {
		state *providerState
		old   cliproxy.Credential
		cred  cliproxy.Credential
	}
	mc.mu.Lock()
	polled := make(map[stateKey]cliproxy.Credential, len(mc.remote))
	for key, s := range mc.remote {
		polled[key] = s.currentCredential()
	}
	plan := planRemote(creds, polled, func(id string) bool { return mc.factories[id] != nil })

	var removed, added []*providerState
	var stayed []kept
	for key, s := range mc.remote {
		if want, ok := plan[key]; ok && sameCredential(want, polled[key]) {
			stayed = append(stayed, kept{state: s, old: polled[key], cred: want})
			continue
		}
		delete(mc.remote, key)
		removed = append(removed, s)
	}
	for key, cred := range plan {
		if _, ok := mc.remote[key]; ok {
			continue
		}
		s := mc.factories[key.provider](cred)
		mc.remote[key] = s
		added = append(added, s)
	}
	mc.mu.Unlock()

	byKey := func(states []*providerState) {
		sort.Slice(states, func(i, j int) bool { return states[i].key().String() < states[j].key().String() })
	}
	byKey(removed)
	byKey(added)
	sort.Slice(stayed, func(i, j int) bool { return stayed[i].state.key().String() < stayed[j].state.key().String() })

	for _, s := range removed {
		s.halt()
		log.Printf("[%s] remote account removed", s.logName())
	}
	for _, k := range stayed {
		previousListing := k.state.setCredential(k.cred, now)
		logQuotaCooldown(k.state, k.old.QuotaCooldownUntil.After(previousListing), k.cred.QuotaCooldownUntil, now)
	}
	for _, s := range added {
		log.Printf("[%s] remote account added (read every %s, max_age %s)", s.logName(), s.interval, s.maxAge)
		logQuotaCooldown(s, false, s.currentCredential().QuotaCooldownUntil, now)
		mc.startState(s)
	}
	return nil
}

// logQuotaCooldown logs a credential entering or leaving a quota cooldown.
// wasIn says whether the previous listing showed one still running.
func logQuotaCooldown(s *providerState, wasIn bool, until, now time.Time) {
	isIn := until.After(now)
	switch {
	case isIn && !wasIn:
		log.Printf("[%s] in quota cooldown until %s", s.logName(), until.Local().Format(time.RFC3339))
	case wasIn && !isIn:
		log.Printf("[%s] quota cooldown ended", s.logName())
	}
}

// sameCredential reports whether a listed credential is the one a state
// already reads. Status and cooldown are left out: they move on their own,
// and a new state would start with no cache.
func sameCredential(a, b cliproxy.Credential) bool {
	return a.Name == b.Name && a.AuthIndex == b.AuthIndex
}

// planRemote picks at most one proxy-held credential per (provider, account)
// to poll. It skips disabled credentials, providers with no remote reader, and
// credentials with no auth index, since the api-call cannot pick a token
// without one. An account that is also logged in locally is kept: the
// collector reports the newest successful reading of the two. A credential
// whose status is unavailable is kept too: that is the proxy's view of its own
// traffic, and the upstream may still answer for it. Among duplicates the one
// already polled stays, else the lowest name wins.
func planRemote(creds []cliproxy.Credential, polled map[stateKey]cliproxy.Credential, supported func(provider string) bool) map[stateKey]cliproxy.Credential {
	plan := make(map[stateKey]cliproxy.Credential)
	for _, cred := range creds {
		if cred.Disabled || strings.TrimSpace(cred.AuthIndex) == "" {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(cred.Provider))
		if !supported(id) {
			continue
		}
		key := stateKey{provider: id, account: accountLabel(cred.Email)}

		current, isPolled := polled[key]
		chosen, have := plan[key]
		switch {
		case !have:
			plan[key] = cred
		case isPolled && sameCredential(chosen, current):
			// Keep the credential already being polled.
		case isPolled && sameCredential(cred, current):
			plan[key] = cred
		case cred.Name < chosen.Name:
			plan[key] = cred
		}
	}
	return plan
}
