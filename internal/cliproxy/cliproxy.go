// Package cliproxy reads the credentials a CLIProxyAPI server holds through
// its management API, and sends requests upstream as one of them.
//
// Nothing here logs the management key, a token, a raw listing, or an
// upstream response.
package cliproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// AuthFilesPath lists the credentials the proxy holds.
	AuthFilesPath = "/v0/management/auth-files"
	// APICallPath makes the proxy send a request upstream as one credential.
	APICallPath = "/v8/management/requests/api-call"
	// TokenPlaceholder stands for the credential's token in an api-call
	// request: the proxy replaces it before sending upstream.
	TokenPlaceholder = "$TOKEN$"
	// DefaultKeyService is the keychain service holding the management key.
	DefaultKeyService = "cliproxyapi-management"

	defaultTimeout = 30 * time.Second
)

// ErrUnauthorized means the proxy rejected the management key.
var ErrUnauthorized = errors.New("cliproxy: management key rejected (401)")

// Credential is one auth file the proxy holds.
type Credential struct {
	Name      string
	Provider  string
	Email     string
	AuthIndex string
	Status    string
	Disabled  bool
	// QuotaCooldownUntil is when the proxy will use the credential again, for a
	// credential-wide suspension caused by quota: the latest retry_at among
	// cooldowns of scope "credential" and reason "credential_quota". Zero when
	// there is none. The listing's next_retry_after is not used: the proxy also
	// sets it for error backoffs that say nothing about quota.
	QuotaCooldownUntil time.Time
}

// Client talks to one CLIProxyAPI management API.
type Client struct {
	BaseURL string
	Key     func() (string, error)
	HTTP    *http.Client
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: defaultTimeout}
}

func (c *Client) url(path string) string {
	return strings.TrimRight(c.BaseURL, "/") + path
}

// do sends a management request. Any status but 200 is an error, and a 401
// also tells cached keys to re-read theirs.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	if c.Key == nil {
		return nil, errors.New("cliproxy: no management key source")
	}
	key, err := c.Key()
	if err != nil {
		return nil, fmt.Errorf("cliproxy: management key: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("cliproxy: %s %s: %w", req.Method, req.URL.Path, err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		keyGeneration.Add(1)
		return nil, ErrUnauthorized
	}
	return nil, fmt.Errorf("cliproxy: %s %s: %s", req.Method, req.URL.Path, resp.Status)
}

// Credentials lists the auth files the proxy holds. The listing carries
// tokens, so it is decoded and dropped, never logged.
func (c *Client) Credentials(ctx context.Context) ([]Credential, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(AuthFilesPath), nil)
	if err != nil {
		return nil, fmt.Errorf("cliproxy: %w", err)
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var listing struct {
		Files []struct {
			Name      string `json:"name"`
			Provider  string `json:"provider"`
			Type      string `json:"type"`
			Email     string `json:"email"`
			AuthIndex string `json:"auth_index"`
			Status    string `json:"status"`
			Disabled  bool   `json:"disabled"`
			Cooldowns []struct {
				Scope   string `json:"scope"`
				Reason  string `json:"reason"`
				RetryAt string `json:"retry_at"`
			} `json:"cooldowns"`
		} `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listing); err != nil {
		// Deliberately not the body: the listing carries tokens.
		return nil, errors.New("cliproxy: listing is not valid JSON")
	}

	creds := make([]Credential, 0, len(listing.Files))
	for _, f := range listing.Files {
		provider := f.Provider
		if provider == "" {
			provider = f.Type
		}
		cred := Credential{
			Name:      f.Name,
			Provider:  provider,
			Email:     f.Email,
			AuthIndex: f.AuthIndex,
			Status:    f.Status,
			Disabled:  f.Disabled,
		}
		for _, cd := range f.Cooldowns {
			if cd.Scope != "credential" || cd.Reason != "credential_quota" {
				continue
			}
			if t, err := time.Parse(time.RFC3339, cd.RetryAt); err == nil && t.After(cred.QuotaCooldownUntil) {
				cred.QuotaCooldownUntil = t
			}
		}
		creds = append(creds, cred)
	}
	return creds, nil
}

// CredentialTransport returns a RoundTripper that sends each request upstream
// as the credential with the given auth index, through the proxy's api-call.
// The request should carry TokenPlaceholder where the token goes. The response
// is the upstream's: any status the upstream answered, including 4xx and 5xx,
// comes back as a response, and only a failure of the proxy itself is an error.
func (c *Client) CredentialTransport(authIndex string) http.RoundTripper {
	return credentialTransport{client: c, authIndex: authIndex}
}

type credentialTransport struct {
	client    *Client
	authIndex string
}

type apiCallRequest struct {
	AuthIndex string            `json:"auth_index"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Header    map[string]string `json:"header,omitempty"`
	Data      string            `json:"data,omitempty"`
}

type apiCallResponse struct {
	StatusCode int                 `json:"status_code"`
	Header     map[string][]string `json:"header"`
	Body       string              `json:"body"`
}

func (t credentialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var data []byte
	if req.Body != nil {
		var err error
		data, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("cliproxy: reading request body: %w", err)
		}
	}
	call := apiCallRequest{
		AuthIndex: t.authIndex,
		Method:    req.Method,
		URL:       req.URL.String(),
		Header:    make(map[string]string, len(req.Header)),
		Data:      string(data),
	}
	for name, values := range req.Header {
		call.Header[name] = strings.Join(values, ", ")
	}
	payload, err := json.Marshal(call)
	if err != nil {
		return nil, fmt.Errorf("cliproxy: encoding api-call: %w", err)
	}

	post, err := http.NewRequestWithContext(req.Context(), http.MethodPost, t.client.url(APICallPath), bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("cliproxy: %w", err)
	}
	post.Header.Set("Content-Type", "application/json")
	resp, err := t.client.do(post)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var answer apiCallResponse
	// Deliberately not the body: it holds the upstream's answer for an account.
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return nil, errors.New("cliproxy: api-call answer is not valid JSON")
	}
	if answer.StatusCode == 0 {
		return nil, errors.New("cliproxy: api-call answer has no status_code")
	}

	header := make(http.Header, len(answer.Header))
	for name, values := range answer.Header {
		for _, v := range values {
			header.Add(name, v)
		}
	}
	return &http.Response{
		StatusCode:    answer.StatusCode,
		Status:        fmt.Sprintf("%d %s", answer.StatusCode, http.StatusText(answer.StatusCode)),
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(answer.Body)),
		ContentLength: int64(len(answer.Body)),
		Request:       req,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
	}, nil
}

// keyGeneration counts management 401s. Key sources compare it with the
// value they cached under and re-read when it moved. A source is a bare func,
// so the 401 cannot be routed to the one that produced the key; every cached
// key is dropped instead, which costs one extra keychain read each.
var keyGeneration atomic.Uint64

// KeychainKey returns a key source that reads the management key from the
// macOS keychain item with the given service, caches it, and reads it again
// after the proxy rejects a key.
func KeychainKey(service string) func() (string, error) {
	return cachedKey(func() (string, error) { return keychainPassword(service) })
}

// cachedKey caches read's result until the next management 401.
func cachedKey(read func() (string, error)) func() (string, error) {
	var (
		mu     sync.Mutex
		key    string
		cached bool
		gen    uint64
	)
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		now := keyGeneration.Load()
		if cached && gen == now {
			return key, nil
		}
		k, err := read()
		if err != nil {
			cached = false
			return "", err
		}
		key, cached, gen = k, true, now
		return key, nil
	}
}

func keychainPassword(service string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "security", "find-generic-password", "-s", service, "-w").Output()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("keychain lookup of %q timed out", service)
		}
		return "", fmt.Errorf("keychain has no item for service %q", service)
	}
	key := strings.TrimSpace(string(out))
	if key == "" {
		return "", fmt.Errorf("keychain item for service %q is empty", service)
	}
	return key, nil
}
