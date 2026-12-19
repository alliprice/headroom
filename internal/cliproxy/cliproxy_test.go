package cliproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "mgmt-key"

func staticKey() (string, error) { return testKey, nil }

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL + "/", Key: staticKey, HTTP: srv.Client()}
}

// The listing's shape as CLIProxyAPI serves it, with the token-bearing
// fields reduced to placeholders.
const listingJSON = `{"files":[
  {"name":"claude-1fd47d36-dprice@gmail.com.json","provider":"claude","type":"claude","email":"dprice@gmail.com",
   "auth_index":"72d933e7d4132669","status":"active","disabled":false,"unavailable":false,"id_token":{"plan_type":"x"}},
  {"name":"claude-3334dadd-alli@sibilance.io.json","type":"claude","email":"alli@sibilance.io",
   "auth_index":"2a361c109675bd27","status":"unavailable","disabled":true},
  {"name":"codex-69fac321-dprice@gmail.com-pro.json","provider":"codex","type":"codex","email":"dprice@gmail.com",
   "auth_index":"f64941bdaa9de77a","status":"active","disabled":false}
],"observed_at":"2026-10-31T22:16:03Z"}`

func TestCredentialsDecodesListing(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != AuthFilesPath {
			t.Errorf("request = %s %s, want GET %s", r.Method, r.URL.Path, AuthFilesPath)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+testKey {
			t.Errorf("Authorization = %q, want the management key as a Bearer token", got)
		}
		w.Write([]byte(listingJSON))
	})

	creds, err := c.Credentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Credential{
		{Name: "claude-1fd47d36-dprice@gmail.com.json", Provider: "claude", Email: "dprice@gmail.com", AuthIndex: "72d933e7d4132669", Status: "active"},
		// provider missing: falls back to type.
		{Name: "claude-3334dadd-alli@sibilance.io.json", Provider: "claude", Email: "alli@sibilance.io", AuthIndex: "2a361c109675bd27", Status: "unavailable", Disabled: true},
		{Name: "codex-69fac321-dprice@gmail.com-pro.json", Provider: "codex", Email: "dprice@gmail.com", AuthIndex: "f64941bdaa9de77a", Status: "active"},
	}
	if len(creds) != len(want) {
		t.Fatalf("got %d credentials, want %d", len(creds), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(creds[i], want[i]) {
			t.Errorf("credential %d = %#v, want %#v", i, creds[i], want[i])
		}
	}
}

// Cooldowns as the listing serves them: a credential-wide quota suspension,
// the model-scope entries that come with it, and entries of other reasons.
const cooldownListingJSON = `{"files":[
  {"name":"weekly.json","provider":"claude","email":"a@example.com","auth_index":"a","next_retry_after":"2026-12-19T15:00:00Z",
   "cooldowns":[
     {"scope":"model","model_key":"claude-opus","reason":"model_quota","retry_at":"2026-12-25T00:00:00Z","remaining_seconds":9},
     {"scope":"credential","reason":"credential_quota","retry_at":"2026-12-19T14:00:25.001574Z","remaining_seconds":1}]},
  {"name":"other-reasons.json","provider":"claude","email":"b@example.com","auth_index":"b",
   "cooldowns":[
     {"scope":"credential","reason":"auth_error","retry_at":"2026-12-19T14:00:25Z"},
     {"scope":"model","reason":"credential_quota","retry_at":"2026-12-19T14:00:25Z"}]},
  {"name":"null.json","provider":"claude","email":"c@example.com","auth_index":"c","cooldowns":null},
  {"name":"absent.json","provider":"claude","email":"d@example.com","auth_index":"d"},
  {"name":"two.json","provider":"claude","email":"e@example.com","auth_index":"e",
   "cooldowns":[
     {"scope":"credential","reason":"credential_quota","retry_at":"2026-12-19T10:00:00Z"},
     {"scope":"credential","reason":"credential_quota","retry_at":"2026-12-19T12:00:00Z"},
     {"scope":"credential","reason":"credential_quota","retry_at":"not a time"}]}
]}`

func TestCredentialsDecodesQuotaCooldown(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(cooldownListingJSON)) })
	creds, err := c.Credentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]time.Time{
		"weekly.json":        time.Date(2026, 12, 19, 14, 0, 25, 1574000, time.UTC),
		"other-reasons.json": {},
		"null.json":          {},
		"absent.json":        {},
		"two.json":           time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
	}
	if len(creds) != len(want) {
		t.Fatalf("got %d credentials, want %d", len(creds), len(want))
	}
	for _, cred := range creds {
		if got := cred.QuotaCooldownUntil; !got.Equal(want[cred.Name]) {
			t.Errorf("%s QuotaCooldownUntil = %s, want %s", cred.Name, got, want[cred.Name])
		}
	}
}

// apiCallRecord is what the proxy was asked to send upstream.
type apiCallRecord struct {
	Method string
	Path   string
	Auth   string
	Body   map[string]any
}

func serveAPICall(t *testing.T, rec *apiCallRecord, status int, reply string) *Client {
	t.Helper()
	return newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.Method, rec.Path, rec.Auth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&rec.Body); err != nil {
			t.Errorf("api-call body is not JSON: %v", err)
		}
		w.WriteHeader(status)
		io.WriteString(w, reply)
	})
}

func TestCredentialTransportSendsThroughAPICall(t *testing.T) {
	var rec apiCallRecord
	c := serveAPICall(t, &rec, http.StatusOK,
		`{"status_code":429,"header":{"retry-after":["120"],"Set-Cookie":["a=1","b=2"]},"body":"{\"error\":\"slow down\"}"}`)

	client := &http.Client{Transport: c.CredentialTransport("72d933e7d4132669")}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.anthropic.com/api/oauth/usage?x=1", strings.NewReader(`{"k":"v"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+TokenPlaceholder)
	req.Header.Add("Accept", "a/b")
	req.Header.Add("Accept", "c/d")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if rec.Method != http.MethodPost || rec.Path != APICallPath || rec.Auth != "Bearer "+testKey {
		t.Errorf("proxy saw %s %s with %q, want POST %s with the management key", rec.Method, rec.Path, rec.Auth, APICallPath)
	}
	if rec.Body["auth_index"] != "72d933e7d4132669" || rec.Body["method"] != "POST" ||
		rec.Body["url"] != "https://api.anthropic.com/api/oauth/usage?x=1" || rec.Body["data"] != `{"k":"v"}` {
		t.Errorf("api-call = %v", rec.Body)
	}
	header, _ := rec.Body["header"].(map[string]any)
	if header["Authorization"] != "Bearer $TOKEN$" {
		t.Errorf("Authorization = %v, want the placeholder kept", header["Authorization"])
	}
	if header["Accept"] != "a/b, c/d" {
		t.Errorf("Accept = %v, want the values joined", header["Accept"])
	}

	if resp.StatusCode != 429 || resp.Status != "429 Too Many Requests" {
		t.Errorf("status = %d %q", resp.StatusCode, resp.Status)
	}
	if got := resp.Header.Get("Retry-After"); got != "120" {
		t.Errorf("Retry-After = %q, want it canonicalized from retry-after", got)
	}
	if got := resp.Header.Values("Set-Cookie"); len(got) != 2 {
		t.Errorf("Set-Cookie = %v, want both values", got)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != `{"error":"slow down"}` || resp.ContentLength != int64(len(body)) {
		t.Errorf("body = %q, length %d", body, resp.ContentLength)
	}
	if resp.Request != req {
		t.Error("response does not carry its request")
	}
}

func TestCredentialTransportWithoutBodySendsNoData(t *testing.T) {
	var rec apiCallRecord
	c := serveAPICall(t, &rec, http.StatusOK, `{"status_code":200,"body":"{}"}`)
	req, _ := http.NewRequest(http.MethodGet, "https://api.anthropic.com/api/oauth/profile", nil)
	resp, err := c.CredentialTransport("a").RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, ok := rec.Body["data"]; ok {
		t.Errorf("a request without a body sent data: %v", rec.Body["data"])
	}
	if resp.StatusCode != 200 || resp.Status != "200 OK" {
		t.Errorf("status = %d %q", resp.StatusCode, resp.Status)
	}
}

func TestCredentialTransportErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		reply  string
	}{
		{"management failure", http.StatusBadGateway, `{"status_code":200,"body":"secret-account-data"}`},
		{"management rejects key", http.StatusUnauthorized, ``},
		{"zero status_code", http.StatusOK, `{"status_code":0,"body":"secret-account-data"}`},
		{"missing status_code", http.StatusOK, `{"body":"secret-account-data"}`},
		{"not JSON", http.StatusOK, `secret-account-data`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var rec apiCallRecord
			c := serveAPICall(t, &rec, tt.status, tt.reply)
			req, _ := http.NewRequest(http.MethodGet, "https://api.anthropic.com/api/oauth/usage", nil)
			resp, err := c.CredentialTransport("a").RoundTrip(req)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("got status %d, want an error", resp.StatusCode)
			}
			if strings.Contains(err.Error(), "secret-account-data") {
				t.Errorf("error carries the response body: %v", err)
			}
		})
	}
}

func TestCredentialsUnauthorizedClearsCachedKey(t *testing.T) {
	var reads atomic.Int32
	key := cachedKey(func() (string, error) {
		reads.Add(1)
		return testKey, nil
	})
	var status atomic.Int32
	status.Store(http.StatusOK)

	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		w.Write([]byte(`{"files":[]}`))
	})
	c.Key = key

	for i := 0; i < 3; i++ {
		if _, err := c.Credentials(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("key read %d times over three good calls, want 1 (cached)", got)
	}

	status.Store(http.StatusUnauthorized)
	_, err := c.Credentials(context.Background())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}

	status.Store(http.StatusOK)
	if _, err := c.Credentials(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := reads.Load(); got != 2 {
		t.Fatalf("key read %d times, want 2: a 401 must drop the cached key", got)
	}
}

func TestCredentialsServerError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	if _, err := c.Credentials(context.Background()); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err = %v, want a 502 error", err)
	}
}

func TestCredentialsKeyError(t *testing.T) {
	c := &Client{BaseURL: "http://127.0.0.1:1", Key: func() (string, error) { return "", errors.New("no keychain item") }}
	if _, err := c.Credentials(context.Background()); err == nil {
		t.Fatal("a key failure must fail the listing")
	}
}

// KeychainKey shells out to security(1); a stand-in on PATH counts the reads.
func TestKeychainKeyCachesUntilUnauthorized(t *testing.T) {
	bin := t.TempDir()
	count := filepath.Join(t.TempDir(), "reads")
	script := "#!/bin/sh\n" +
		"[ \"$1 $2 $3 $4\" = \"find-generic-password -s test-service -w\" ] || exit 44\n" +
		"echo x >> '" + count + "'\n" +
		"echo ' " + testKey + " '\n"
	if err := os.WriteFile(filepath.Join(bin, "security"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	reads := func() int {
		data, _ := os.ReadFile(count)
		return strings.Count(string(data), "x")
	}

	key := KeychainKey("test-service")
	for i := 0; i < 3; i++ {
		got, err := key()
		if err != nil || got != testKey {
			t.Fatalf("key() = %q, %v; want the trimmed keychain value", got, err)
		}
	}
	if n := reads(); n != 1 {
		t.Fatalf("security ran %d times, want 1", n)
	}

	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	c.Key = key
	if _, err := c.Credentials(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
	if _, err := key(); err != nil {
		t.Fatal(err)
	}
	if n := reads(); n != 2 {
		// The rejected call used the cached key; the 401 then dropped it.
		t.Fatalf("security ran %d times, want 2", n)
	}

	if _, err := KeychainKey("other-service")(); err == nil {
		t.Fatal("a missing keychain item must be an error")
	}
}
