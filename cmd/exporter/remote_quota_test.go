package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alliprice/headroom/internal/cliproxy"
	"github.com/alliprice/headroom/internal/provider"
)

// syncBuffer collects log output from more than one goroutine.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
	})
	return buf
}

func TestRemoteFactoriesUseClaudeTimings(t *testing.T) {
	client := &cliproxy.Client{BaseURL: "http://127.0.0.1:1"}
	factories := remoteFactories(defaultConfig(), client)
	if len(factories) != 1 || factories["claude"] == nil {
		t.Fatalf("factories = %v, want claude only", factories)
	}
	s := factories["claude"](claudeCred("claude-alli", "Alli@Sibilance.io"))
	if !s.remote || s.prov.ID != "claude" || s.key().account != "alli@sibilance.io" || s.cooldown == nil || s.stop == nil {
		t.Fatalf("remote state = %#v", s)
	}
	if s.interval != 20*time.Minute || s.maxAge != 75*time.Minute {
		t.Fatalf("remote timings = %s/%s, want the claude defaults 20m/75m", s.interval, s.maxAge)
	}

	cfg := defaultConfig()
	cfg.Providers["claude"] = providerConfig{Interval: "5m", MaxAge: "30m"}
	s = remoteFactories(cfg, client)["claude"](claudeCred("claude-alli", "alli@sibilance.io"))
	if s.interval != 5*time.Minute || s.maxAge != 30*time.Minute {
		t.Fatalf("overridden timings = %s/%s, want 5m/30m", s.interval, s.maxAge)
	}
}

// Anthropic's usage answer for a Max account, as the endpoint shapes it.
const e2eUsageBody = `{
  "five_hour":{"utilization":30,"resets_at":"2099-01-01T05:00:00Z"},
  "seven_day":{"utilization":8,"resets_at":"2099-01-05T00:00:00Z"},
  "limits":[{"kind":"weekly_scoped","scope":{"model":{"display_name":"Fable"}},"percent":12,"resets_at":"2099-01-05T00:00:00Z"}],
  "extra_usage":{"is_enabled":true,"monthly_limit":10000,"used_credits":2500},
  "iguana_necktie":{"utilization":5,"resets_at":"2099-02-01T00:00:00Z","limit_dollars":250,"used_dollars":12.5,"remaining_dollars":237.5}
}`

const e2eProfileBody = `{"organization":{"plan_display_name":"Ultra"}}`

// fakeProxy serves the listing and the api-call the way CLIProxyAPI does, and
// answers each upstream URL from a table.
type fakeProxy struct {
	*httptest.Server
	mu       sync.Mutex
	calls    []map[string]any
	upstream map[string]fakeUpstream
}

type fakeUpstream struct {
	status int
	header map[string][]string
	body   string
}

func newFakeProxy(t *testing.T, listing string) *fakeProxy {
	t.Helper()
	p := &fakeProxy{upstream: map[string]fakeUpstream{
		"https://api.anthropic.com/api/oauth/usage":   {status: 200, body: e2eUsageBody},
		"https://api.anthropic.com/api/oauth/profile": {status: 200, body: e2eProfileBody},
	}}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case cliproxy.AuthFilesPath:
			io.WriteString(w, listing)
		case cliproxy.APICallPath:
			var call map[string]any
			if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
				t.Errorf("api-call body: %v", err)
			}
			p.mu.Lock()
			p.calls = append(p.calls, call)
			up, ok := p.upstream[call["url"].(string)]
			p.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"status_code": up.status, "header": up.header, "body": up.body})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *fakeProxy) set(url string, up fakeUpstream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.upstream[url] = up
}

func (p *fakeProxy) client() *cliproxy.Client {
	return &cliproxy.Client{BaseURL: p.URL, Key: func() (string, error) { return "mgmt", nil }, HTTP: p.Client()}
}

const e2eListing = `{"files":[
  {"name":"claude-3334dadd-alli@sibilance.io.json","provider":"claude","email":"alli@sibilance.io","auth_index":"2a","status":"active"},
  {"name":"codex-69fac321-dprice@gmail.com-pro.json","provider":"codex","email":"dprice@gmail.com","auth_index":"f6"}
]}`

// newRealRemoteCollector lists the fake proxy through the real client and
// returns the state it made for alli, which has not polled yet.
func newRealRemoteCollector(t *testing.T, p *fakeProxy) (*multiCollector, *providerState) {
	t.Helper()
	// Nothing may reach Anthropic except through the proxy.
	stray := &failingTransport{}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = stray
	t.Cleanup(func() {
		http.DefaultTransport = oldTransport
		stray.mu.Lock()
		defer stray.mu.Unlock()
		if len(stray.urls) != 0 {
			t.Errorf("requests outside the proxy client: %v", stray.urls)
		}
	})

	client := p.client()
	mc := newMultiCollector()
	mc.startState = func(*providerState) {}
	mc.enableRemote(client, remoteFactories(defaultConfig(), client), time.Hour)
	if err := mc.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if len(mc.remote) != 1 {
		t.Fatalf("remote states = %d, want alli only (codex has no remote reader)", len(mc.remote))
	}
	return mc, mc.remote[stateKey{"claude", "alli@sibilance.io"}]
}

// End to end through the real cliproxy client: a remote account's fetch asks
// Anthropic for usage and profile as its credential, through the api-call.
func TestRemoteFetchReadsUsageAndPlanThroughAPICall(t *testing.T) {
	p := newFakeProxy(t, e2eListing)
	mc, s := newRealRemoteCollector(t, p)

	if err := s.fetch(); err != nil {
		t.Fatal(err)
	}

	p.mu.Lock()
	urls := make([]string, 0, len(p.calls))
	for _, call := range p.calls {
		urls = append(urls, call["url"].(string))
		if call["auth_index"] != "2a" || call["method"] != "GET" {
			t.Errorf("api-call = %v, want GET as credential 2a", call)
		}
		header, _ := call["header"].(map[string]any)
		if header["Authorization"] != "Bearer $TOKEN$" {
			t.Errorf("Authorization = %v, want the placeholder", header["Authorization"])
		}
	}
	p.mu.Unlock()
	if want := "https://api.anthropic.com/api/oauth/usage,https://api.anthropic.com/api/oauth/profile"; strings.Join(urls, ",") != want {
		t.Fatalf("upstream URLs = %v, want usage then profile", urls)
	}

	families := gatherCollector(t, mc)
	account := "alli@sibilance.io"
	for category, want := range map[string]float64{"Session": 0.3, "Weekly": 0.08, "Fable": 0.12} {
		labels := map[string]string{"account": account, "category": category}
		if got := gaugeWith(t, families, "llm_quota_utilization_ratio", labels); got != want {
			t.Errorf("%s = %v, want %v", category, got, want)
		}
	}
	if got := gaugeWith(t, families, "llm_extra_utilization_ratio", map[string]string{"account": account}); got != 0.25 {
		t.Errorf("extra utilization = %v, want 0.25", got)
	}
	credit := map[string]string{"account": account, "credit": "Cloud sessions"}
	if got := gaugeWith(t, families, "llm_credit_limit_dollars", credit); got != 250 {
		t.Errorf("credit limit = %v, want 250", got)
	}
	if got := gaugeWith(t, families, "llm_plan_info", map[string]string{"account": account, "plan": "Ultra"}); got != 1 {
		t.Errorf("plan info = %v, want 1", got)
	}
	for _, name := range []string{"llm_scrape_success", "llm_scrape_fresh"} {
		if got := gaugeWith(t, families, name, map[string]string{"account": account}); got != 1 {
			t.Errorf("%s = %v, want 1", name, got)
		}
	}
}

// A 429 from Anthropic arrives through the api-call as an upstream status; its
// Retry-After pushes the next poll out like it does for a local login.
func TestRemoteUpstream429HonorsRetryAfter(t *testing.T) {
	logs := captureLog(t)
	p := newFakeProxy(t, e2eListing)
	p.set("https://api.anthropic.com/api/oauth/usage", fakeUpstream{
		status: 429, header: map[string][]string{"Retry-After": {"2593"}}, body: `{"error":"rate_limit"}`,
	})
	_, s := newRealRemoteCollector(t, p)

	err := s.fetch()
	if err == nil {
		t.Fatal("a 429 was a success")
	}
	wait, ok := provider.RetryAfter(err)
	if !ok || wait != 2593*time.Second {
		t.Fatalf("RetryAfter = %s, %v; want 2593s", wait, ok)
	}
	if delay := nextDelay(s.interval, err); delay != 2593*time.Second || delay <= s.interval {
		t.Fatalf("next delay = %s, want the Retry-After past the %s interval", delay, s.interval)
	}
	s.mu.RLock()
	success := s.lastSuccess
	s.mu.RUnlock()
	if success {
		t.Error("a 429 left the state a success")
	}
	if strings.Contains(logs.String(), "rate_limit") {
		t.Errorf("log carries the upstream body:\n%s", logs)
	}
}

// A proxy that fails the api-call is a failed read, not an upstream answer.
func TestRemoteProxyFailureIsAFailedRead(t *testing.T) {
	p := newFakeProxy(t, e2eListing)
	p.mu.Lock()
	delete(p.upstream, "https://api.anthropic.com/api/oauth/usage") // the proxy answers 502
	p.mu.Unlock()
	_, s := newRealRemoteCollector(t, p)
	if err := s.fetch(); err == nil {
		t.Fatal("a proxy failure was a success")
	} else if _, ok := provider.RetryAfter(err); ok {
		t.Fatalf("a proxy failure carried a Retry-After: %v", err)
	}
}

// failingTransport stands in for http.DefaultTransport and fails any request
// that reaches it.
type failingTransport struct {
	mu   sync.Mutex
	urls []string
}

func (f *failingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.urls = append(f.urls, r.URL.String())
	f.mu.Unlock()
	return nil, errors.New("unexpected HTTP request")
}

func TestLogWait(t *testing.T) {
	state := newLocalState(provider.Provider{ID: "claude"}, func() string { return "dprice@gmail.com" }, 20*time.Minute, 75*time.Minute)
	limited := &provider.HTTPStatusError{Code: 429, Status: "429 Too Many Requests"}
	unavailable := &provider.HTTPStatusError{Code: 503, Status: "503 Service Unavailable"}
	for _, tt := range []struct {
		name string
		err  error
		want string // "" means no line
	}{
		{"long wait", &provider.RetryAfterError{Wait: 37 * time.Minute, Err: limited}, "[claude dprice@gmail.com] rate limited; server asked to wait 37m0s; next poll in 37m0s"},
		{"zero wait", &provider.RetryAfterError{Wait: 0, Err: limited}, "[claude dprice@gmail.com] rate limited; server asked to wait 0s; next poll in 20m0s"},
		{"short wait", &provider.RetryAfterError{Wait: 30 * time.Second, Err: limited}, "[claude dprice@gmail.com] rate limited; server asked to wait 30s; next poll in 20m0s"},
		{"no header", limited, "[claude dprice@gmail.com] rate limited; no Retry-After; next poll in 20m0s"},
		{"non-429 wait", &provider.RetryAfterError{Wait: time.Minute, Err: unavailable}, "[claude dprice@gmail.com] server asked to wait 1m0s; next poll in 20m0s"},
		{"plain error", errors.New("boom"), ""},
		{"success", nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			state.logWait(tt.err, nextDelay(state.interval, tt.err))
			got := strings.TrimSpace(logs.String())
			if got != tt.want {
				t.Fatalf("log = %q, want %q", got, tt.want)
			}
		})
	}
}

// The poll loop logs the wait itself, whatever the provider wrapped it in.
func TestRunLogsRetryAfterFromHumanizedClaudeError(t *testing.T) {
	logs := captureLog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	state := newLocalState(provider.NewClaude(provider.ClaudeSource{
		Token:   func() (string, error) { return "sk-test", nil },
		Client:  srv.Client(),
		BaseURL: srv.URL,
	}), nil, 20*time.Minute, 75*time.Minute)

	done := make(chan struct{})
	go func() { state.run(); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "next poll in") {
		if time.Now().After(deadline) {
			t.Fatalf("no wait line logged:\n%s", logs)
		}
		time.Sleep(5 * time.Millisecond)
	}
	state.halt()
	<-done

	want := "[claude unknown] rate limited; server asked to wait 2m0s; next poll in 20m0s"
	if !strings.Contains(logs.String(), want) {
		t.Fatalf("log missing %q:\n%s", want, logs)
	}
}
