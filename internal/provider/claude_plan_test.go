package provider

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

const planUsageBody = `{"five_hour":{"utilization":5,"resets_at":"2099-01-01T00:00:00Z"}}`

// planServer answers usage and profile and counts requests to each. The
// profile answer is set by the test.
type planServer struct {
	*httptest.Server
	mu      sync.Mutex
	usage   int
	profile int
	status  int
	body    string
	wait    string   // Retry-After of the profile answer, when set
	auth    []string // Authorization of each profile request
	beta    []string
}

func newPlanServer(t *testing.T) *planServer {
	t.Helper()
	ps := &planServer{status: http.StatusOK, body: `{"organization":{"plan_display_name":" Ultra "}}`}
	ps.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ps.mu.Lock()
		defer ps.mu.Unlock()
		switch r.URL.Path {
		case claudeUsagePath:
			ps.usage++
			if r.Header.Get("Authorization") == "Bearer sk-old" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(planUsageBody))
		case claudeProfilePath:
			ps.profile++
			ps.auth = append(ps.auth, r.Header.Get("Authorization"))
			ps.beta = append(ps.beta, r.Header.Get("anthropic-beta"))
			if ps.wait != "" {
				w.Header().Set("Retry-After", ps.wait)
			}
			w.WriteHeader(ps.status)
			w.Write([]byte(ps.body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ps.Close)
	return ps
}

func (ps *planServer) counts() (usage, profile int) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.usage, ps.profile
}

func (ps *planServer) answer(status int, body string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.status, ps.body = status, body
}

// fakeClaudeClock replaces claudeNow for one test.
func fakeClaudeClock(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	now := start
	old := claudeNow
	claudeNow = func() time.Time { return now }
	t.Cleanup(func() { claudeNow = old })
	return &now
}

func TestClaudeReadsPlanOnlyWhenAsked(t *testing.T) {
	ps := newPlanServer(t)
	src := ClaudeSource{Token: func() (string, error) { return "sk-test", nil }, Client: ps.Client(), BaseURL: ps.URL}

	res, _, err := NewClaude(src).Fetch()
	if err != nil {
		t.Fatal(err)
	}
	if usage, profile := ps.counts(); usage != 1 || profile != 0 || res.Plan != "" {
		t.Fatalf("without ReadPlan: usage %d, profile %d, plan %q; want 1, 0, empty", usage, profile, res.Plan)
	}

	src.ReadPlan = true
	res, _, err = NewClaude(src).Fetch()
	if err != nil {
		t.Fatal(err)
	}
	if usage, profile := ps.counts(); usage != 2 || profile != 1 {
		t.Fatalf("with ReadPlan: usage %d, profile %d; want 2, 1", usage, profile)
	}
	if res.Plan != "Ultra" {
		t.Errorf("Plan = %q, want the trimmed plan_display_name", res.Plan)
	}
	if ps.auth[0] != "Bearer sk-test" || ps.beta[0] != claudeOAuthBeta {
		t.Errorf("profile request carried %q / %q, want the usage token and beta header", ps.auth[0], ps.beta[0])
	}
}

func TestClaudePlanCachedForSixHours(t *testing.T) {
	now := fakeClaudeClock(t, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	ps := newPlanServer(t)
	p := NewClaude(ClaudeSource{Token: func() (string, error) { return "sk-test", nil }, Client: ps.Client(), BaseURL: ps.URL, ReadPlan: true})

	fetch := func() string {
		t.Helper()
		res, _, err := p.Fetch()
		if err != nil {
			t.Fatal(err)
		}
		return res.Plan
	}
	if got := fetch(); got != "Ultra" {
		t.Fatalf("plan = %q", got)
	}
	ps.answer(http.StatusOK, `{"organization":{"plan_display_name":"Max"}}`)

	*now = now.Add(6*time.Hour - time.Second)
	if got := fetch(); got != "Ultra" {
		t.Errorf("plan = %q just under 6h, want the cached Ultra", got)
	}
	if _, profile := ps.counts(); profile != 1 {
		t.Errorf("profile read %d times under 6h, want 1", profile)
	}

	*now = now.Add(time.Second)
	if got := fetch(); got != "Max" {
		t.Errorf("plan = %q at 6h, want the new Max", got)
	}
	if _, profile := ps.counts(); profile != 2 {
		t.Errorf("profile read %d times at 6h, want 2", profile)
	}
}

func TestClaudePlanReadFailureKeepsFetchAndPlan(t *testing.T) {
	now := fakeClaudeClock(t, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	ps := newPlanServer(t)
	p := NewClaude(ClaudeSource{Token: func() (string, error) { return "sk-test", nil }, Client: ps.Client(), BaseURL: ps.URL, ReadPlan: true})

	if res, _, err := p.Fetch(); err != nil || res.Plan != "Ultra" {
		t.Fatalf("first fetch = %v, %v", res, err)
	}

	ps.answer(http.StatusInternalServerError, `oops`)
	*now = now.Add(7 * time.Hour)
	res, _, err := p.Fetch()
	if err != nil {
		t.Fatalf("a failed profile read failed the fetch: %v", err)
	}
	if res.Plan != "Ultra" || len(res.Categories) != 1 {
		t.Errorf("plan %q, %d categories; want Ultra and the usage data", res.Plan, len(res.Categories))
	}

	// The failure was not cached: the next fetch asks again.
	ps.answer(http.StatusOK, `{"organization":{"plan_display_name":"Max"}}`)
	if res, _, _ := p.Fetch(); res.Plan != "Max" {
		t.Errorf("plan = %q after recovery, want Max", res.Plan)
	}
	if _, profile := ps.counts(); profile != 3 {
		t.Errorf("profile read %d times, want 3", profile)
	}
}

func TestClaudePlanFailureWithNothingCachedIsEmpty(t *testing.T) {
	ps := newPlanServer(t)
	ps.answer(http.StatusInternalServerError, `oops`)
	p := NewClaude(ClaudeSource{Token: func() (string, error) { return "sk-test", nil }, Client: ps.Client(), BaseURL: ps.URL, ReadPlan: true})
	res, _, err := p.Fetch()
	if err != nil || res.Plan != "" {
		t.Fatalf("Fetch = plan %q, err %v; want an empty plan and no error", res.Plan, err)
	}
}

func TestClaudePlanReadUsesRefreshedToken(t *testing.T) {
	ps := newPlanServer(t)
	p := NewClaude(ClaudeSource{
		Token:    func() (string, error) { return "sk-old", nil },
		Refresh:  func() (string, error) { return "sk-new", nil },
		Client:   ps.Client(),
		BaseURL:  ps.URL,
		ReadPlan: true,
	})
	res, _, err := p.Fetch()
	if err != nil || res.Plan != "Ultra" {
		t.Fatalf("Fetch = %v, %v", res, err)
	}
	if len(ps.auth) != 1 || ps.auth[0] != "Bearer sk-new" {
		t.Errorf("profile Authorization = %v, want the refreshed token", ps.auth)
	}
}

func TestClaudePlanNotReadAfterFailedUsage(t *testing.T) {
	ps := newPlanServer(t)
	p := NewClaude(ClaudeSource{Token: func() (string, error) { return "sk-old", nil }, Client: ps.Client(), BaseURL: ps.URL, ReadPlan: true})
	if _, _, err := p.Fetch(); err == nil {
		t.Fatal("want a usage failure")
	}
	if _, profile := ps.counts(); profile != 0 {
		t.Errorf("profile read %d times after a failed usage read, want 0", profile)
	}
}

// A different token may be a different account, so its plan is never the
// previous token's.
func TestClaudePlanDroppedWhenTokenChanges(t *testing.T) {
	ps := newPlanServer(t)
	token := "sk-a"
	p := NewClaude(ClaudeSource{Token: func() (string, error) { return token, nil }, Client: ps.Client(), BaseURL: ps.URL, ReadPlan: true})

	if res, _, err := p.Fetch(); err != nil || res.Plan != "Ultra" {
		t.Fatalf("first fetch = %v, %v", res, err)
	}
	ps.answer(http.StatusOK, `{"organization":{"plan_display_name":"Max"}}`)
	token = "sk-b"
	if res, _, err := p.Fetch(); err != nil || res.Plan != "Max" {
		t.Fatalf("a new token's fetch = %v, %v; want it read again", res, err)
	}

	ps.answer(http.StatusInternalServerError, `oops`)
	token = "sk-c"
	res, _, err := p.Fetch()
	if err != nil {
		t.Fatalf("a failed profile read failed the fetch: %v", err)
	}
	if res.Plan != "" {
		t.Errorf("plan = %q after a token change and a failed read, want none", res.Plan)
	}
}

func TestClaudePlanWaitsOutRetryAfter(t *testing.T) {
	now := fakeClaudeClock(t, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	ps := newPlanServer(t)
	p := NewClaude(ClaudeSource{Token: func() (string, error) { return "sk-test", nil }, Client: ps.Client(), BaseURL: ps.URL, ReadPlan: true})
	if res, _, _ := p.Fetch(); res.Plan != "Ultra" {
		t.Fatalf("plan = %q", res.Plan)
	}

	*now = now.Add(7 * time.Hour)
	ps.mu.Lock()
	ps.status, ps.wait = http.StatusTooManyRequests, "600"
	ps.mu.Unlock()
	res, _, err := p.Fetch()
	if err != nil || res.Plan != "Ultra" {
		t.Fatalf("Fetch = %v, %v; want the kept plan and no error", res, err)
	}
	if _, profile := ps.counts(); profile != 2 {
		t.Fatalf("profile read %d times, want 2", profile)
	}

	*now = now.Add(9 * time.Minute)
	p.Fetch()
	if _, profile := ps.counts(); profile != 2 {
		t.Errorf("profile read %d times inside the Retry-After, want still 2", profile)
	}

	ps.mu.Lock()
	ps.status, ps.wait = http.StatusOK, ""
	ps.mu.Unlock()
	*now = now.Add(time.Minute)
	if res, _, _ := p.Fetch(); res.Plan != "Ultra" {
		t.Errorf("plan = %q", res.Plan)
	}
	if _, profile := ps.counts(); profile != 3 {
		t.Errorf("profile read %d times after the Retry-After, want 3", profile)
	}
}
