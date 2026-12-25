/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ephemeris

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/akhenakh/sgp4"
	"github.com/go-logr/logr"
	"golang.org/x/net/publicsuffix"

	"github.com/thc1006/ntn-operators/pkg/netutil"
)

// SpaceTrackFetcher implements GPFetcher for Space-Track.org OMM JSON endpoints.
// It manages cookie-based authentication with automatic session reuse and
// retry on 401. Credentials are passed per-Fetch call so multiple CRs with
// different Secrets don't interfere.
type SpaceTrackFetcher struct {
	// MinQueryInterval is how long an account's answer to a query is reused; zero disables it.
	MinQueryInterval time.Duration

	cache *gpCache
	now   func() time.Time // test clock; nil means time.Now

	httpClient *http.Client
	baseURL    string // e.g., "https://www.space-track.org"

	mu             sync.Mutex
	activeUsername string // credentials of the current session
	activePassword string
	loggedIn       bool
}

// NewSpaceTrackFetcher creates a SpaceTrack fetcher.
// baseURL is the SpaceTrack API root (e.g., "https://www.space-track.org").
// The httpClient should be created via netutil.NewSafeHTTPClient for SSRF protection.
func NewSpaceTrackFetcher(httpClient *http.Client, baseURL string) *SpaceTrackFetcher {
	// Ensure the client has a cookie jar for session management. Use the public-suffix list
	// so a server cannot set an overly broad domain cookie that would then be sent to other
	// hosts (cookiejar with a nil PublicSuffixList is documented as unsafe). #222 review.
	if httpClient.Jar == nil {
		jar, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
		httpClient.Jar = jar
	}
	// Enforce exact-origin on EVERY redirect hop, not just the initial URL. The fetch is
	// authenticated (a session cookie from the credential Secret) and login re-POSTs the
	// credential body on a 307/308, so a cross-origin redirect must never carry the session
	// or credentials off the trusted Space-Track origin. This is STRICTER than the shared
	// SSRF CheckRedirect (which allows cross-origin public hosts), so overriding it is safe.
	// #222 review blocker 1.
	if base, err := url.Parse(baseURL); err == nil {
		httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if !strings.EqualFold(req.URL.Scheme, base.Scheme) || !strings.EqualFold(req.URL.Host, base.Host) {
				return fmt.Errorf("%w: refusing a Space-Track redirect off the trusted origin %s://%s",
					ErrBadResponse, base.Scheme, base.Host)
			}
			return nil
		}
	}
	return &SpaceTrackFetcher{
		httpClient: httpClient,
		baseURL:    baseURL,
		cache:      &gpCache{},
	}
}

// SpaceTrackQueryInterval is the shortest gap Space-Track's guidelines allow between GP queries.
const SpaceTrackQueryInterval = time.Hour

// ShareCache keeps answers in c's cache, so both fetchers stay within one memory budget.
func (f *SpaceTrackFetcher) ShareCache(c *CelesTrakFetcher) { f.cache = &c.cache }

func (f *SpaceTrackFetcher) time() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

// queryKey names one account's answer to one query. The password is part of it, so a different
// one reaches Space-Track. The prefix keeps it apart from the CelesTrak URLs in the cache.
func queryKey(username, password, gpURL string) string {
	sum := sha256.Sum256([]byte(username + "\x00" + password))
	return "spacetrack:" + hex.EncodeToString(sum[:]) + " " + gpURL
}

// SetCredentials sets the SpaceTrack login credentials.
// Only triggers re-login if the credentials actually changed.
func (f *SpaceTrackFetcher) SetCredentials(username, password string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.activeUsername == username && f.activePassword == password {
		return // no change
	}
	f.activeUsername = username
	f.activePassword = password
	f.loggedIn = false // force re-login on next fetch
}

// Fetch retrieves GP data using previously set credentials (via SetCredentials).
// Deprecated: Use FetchWithCredentials for request-scoped credential isolation.
// spaceTrackRateLimitMsg is the FIXED, classified diagnostic surfaced for a Space-Track
// rate-limit response, so the authenticated response body is never reflected into a public
// CR Condition/Event (#222 review). CelesTrak (unauthenticated) still surfaces its body.
const spaceTrackRateLimitMsg = "Space-Track query rate limit exceeded"

// validateGPURL rejects a query URL that is not on the SAME origin (scheme + host) as the
// configured, operator-trusted Space-Track base — so the authenticated session is never sent
// to a different scheme/host with the CR-controlled URL (#222 review). The base is a fixed
// https://www.space-track.org in production (cmd/main.go), so this transitively forces the
// query to https + www.space-track.org; tests set the base to their httptest origin.
// (Restricting the PATH to the /basicspacedata/ data-API prefix is a deferred hardening; the
// info-leak concern is already closed by not reflecting the response body.)
func (f *SpaceTrackFetcher) validateGPURL(gpURL string) error {
	base, err := url.Parse(f.baseURL)
	if err != nil {
		return fmt.Errorf("invalid Space-Track base URL %q: %w", f.baseURL, err)
	}
	u, err := url.Parse(gpURL)
	if err != nil {
		return fmt.Errorf("%w: invalid Space-Track query URL", ErrInvalidSourceURL)
	}
	if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return fmt.Errorf("%w: Space-Track query URL must be on the configured origin %s://%s (got scheme=%q host=%q)",
			ErrInvalidSourceURL, base.Scheme, base.Host, u.Scheme, u.Host)
	}
	return nil
}

func (f *SpaceTrackFetcher) Fetch(ctx context.Context, gpURL string) (GPFetchResult, error) {
	f.mu.Lock()
	username := f.activeUsername
	password := f.activePassword
	f.mu.Unlock()
	// FetchWithCredentials re-acquires the lock internally.
	return f.FetchWithCredentials(ctx, gpURL, username, password)
}

// FetchWithCredentials retrieves GP data with request-scoped credentials.
// It re-authenticates the shared session when the requested credentials
// differ from the current active session and auto-retries on 401.
//
// The entire login+fetch sequence is serialized under a mutex to prevent
// cookie/session interleaving when concurrent callers use different
// credentials. This preserves correctness for the shared authenticated
// session at the cost of reduced throughput while a fetch is in progress.
func (f *SpaceTrackFetcher) FetchWithCredentials(
	ctx context.Context, gpURL, username, password string,
) (GPFetchResult, error) {
	// Validate the query URL BEFORE logging in: the fetch is authenticated with the
	// credential Secret, so the operator must not be pointed at an arbitrary scheme/host with
	// that session (and must not even spend a login on a misconfigured URL) (#222 review).
	if err := f.validateGPURL(gpURL); err != nil {
		return GPFetchResult{}, err
	}
	if username == "" || password == "" {
		return GPFetchResult{}, fmt.Errorf(
			"SpaceTrack username and password must be non-empty")
	}

	log := logr.FromContextOrDiscard(ctx)

	// Serialize login + HTTP request to keep session/cookie state consistent
	// across the login+fetch sequence when sharing a single authenticated
	// session. The response is decoded as it arrives, so that happens under the lock too.
	f.mu.Lock()
	now := f.time()
	key := queryKey(username, password, gpURL)
	// An empty answer counts too. A miss has a zero time, so it is never recent.
	if e := f.cache.get(key); now.Sub(e.confirmed) < f.MinQueryInterval {
		f.mu.Unlock()
		return GPFetchResult{OMMs: e.omms, SatelliteCount: len(e.omms), FetchedAt: e.confirmed, Reused: true}, nil
	}

	needLogin := !f.loggedIn || f.activeUsername != username || f.activePassword != password
	if needLogin {
		log.V(1).Info("authenticating with SpaceTrack")
		if err := f.doLogin(ctx, username, password); err != nil {
			f.mu.Unlock()
			return GPFetchResult{}, fmt.Errorf("SpaceTrack login failed: %w", err)
		}
		f.activeUsername = username
		f.activePassword = password
		f.loggedIn = true
	}

	omms, err := f.doFetchGP(ctx, gpURL)
	if err != nil && isSessionExpired(err) {
		// On 401, retry login once and re-fetch.
		log.V(1).Info("session expired, re-authenticating")
		if loginErr := f.doLogin(ctx, username, password); loginErr != nil {
			f.mu.Unlock()
			return GPFetchResult{}, fmt.Errorf("SpaceTrack re-login failed: %w", loginErr)
		}
		f.activeUsername = username
		f.activePassword = password
		f.loggedIn = true
		omms, err = f.doFetchGP(ctx, gpURL)
	}

	if err == nil && f.MinQueryInterval > 0 {
		f.cache.put(key, gpCacheEntry{omms: omms, confirmed: now})
	}
	f.mu.Unlock()

	if err != nil {
		return GPFetchResult{}, err
	}

	return GPFetchResult{OMMs: omms, SatelliteCount: len(omms), FetchedAt: now}, nil
}

// doLogin authenticates with SpaceTrack via POST to /ajaxauth/login.
// Caller must hold f.mu.
func (f *SpaceTrackFetcher) doLogin(ctx context.Context, username, password string) error {
	loginURL := f.baseURL + "/ajaxauth/login"

	form := url.Values{
		"identity": {username},
		"password": {password},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loginURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("creating login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent)

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("login request failed: %w", netutil.RedactURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	// Read the login body (small; also drains it for connection reuse). Space-Track
	// signals bad credentials with HTTP 200 + a {"Login":"Failed"} body, so a 200
	// alone does NOT mean authenticated — the body must be inspected (I-20).
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))

	// A 401/403 (e.g. no session cookie issued) is an auth failure too.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: SpaceTrack login rejected (HTTP %d)", ErrAuthFailed, resp.StatusCode)
	}
	if limited := rateLimited(resp, body); limited != nil {
		return limited
	}
	if resp.StatusCode >= http.StatusInternalServerError {
		return &HTTPStatusError{StatusCode: resp.StatusCode, URL: loginURL}
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login returned HTTP %d", resp.StatusCode)
	}
	if loginBodyIndicatesFailure(body) {
		return fmt.Errorf("%w: SpaceTrack rejected the credentials (Login=Failed)", ErrAuthFailed)
	}
	return nil
}

// rateLimited returns the error for a rate-limit answer, or nil. Space-Track also sends one as
// a 500, told apart by its body.
func rateLimited(resp *http.Response, body []byte) error {
	if resp.StatusCode != http.StatusTooManyRequests && (resp.StatusCode != http.StatusInternalServerError ||
		!bytes.Contains(bytes.ToLower(body), []byte("violated your query rate limit"))) {
		return nil
	}
	return &RateLimitError{
		RetryAfter: parseRetryAfter(resp.Header),
		StatusCode: resp.StatusCode,
		Snippet:    spaceTrackRateLimitMsg,
	}
}

// loginBodyIndicatesFailure reports whether a HTTP-200 Space-Track login response
// body indicates rejected credentials. Space-Track returns {"Login":"Failed"} on a
// bad login (a successful login body is empty / cookie-only, so it never carries a
// Login=Failed marker). Parses the documented JSON shape first (whitespace/case-
// tolerant); if the body is not JSON, falls back to requiring BOTH the "login" and
// "failed" tokens (never a bare "failed", to avoid false positives). findings.md I-20.
func loginBodyIndicatesFailure(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	var m map[string]json.RawMessage
	if json.Unmarshal(trimmed, &m) == nil {
		for k, raw := range m {
			if !strings.EqualFold(k, "Login") {
				continue
			}
			var s string
			if json.Unmarshal(raw, &s) == nil && strings.EqualFold(s, "Failed") {
				return true
			}
		}
		return false // valid JSON, no Login=Failed → treat as an authenticated response
	}
	low := bytes.ToLower(trimmed)
	return bytes.Contains(low, []byte(`"login"`)) && bytes.Contains(low, []byte(`"failed"`))
}

// errSessionExpired is a sentinel for 401 detection in retry logic.
var errSessionExpired = fmt.Errorf("SpaceTrack session expired")

// isSessionExpired checks if an error wraps the session expired sentinel.
func isSessionExpired(err error) bool {
	return errors.Is(err, errSessionExpired)
}

// doFetchGP performs the authenticated HTTP request and decodes the element
// sets. Caller must hold f.mu to keep session state consistent.
// On non-OK status, returns an appropriate error (draining the body first).
func (f *SpaceTrackFetcher) doFetchGP(ctx context.Context, gpURL string) ([]sgp4.OMM, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gpURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating GP request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GP request failed: %w", netutil.RedactURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		omms, err := ParseValidOMMs(logr.FromContextOrDiscard(ctx), resp.Body)
		if err != nil {
			return nil, fmt.Errorf("reading OMM JSON: %w", err)
		}
		return omms, nil

	case http.StatusForbidden, http.StatusTooManyRequests:
		// Do NOT reflect the response body: the Space-Track fetch is AUTHENTICATED (a session
		// from the credential Secret) and the URL is CR-controlled, so an authenticated
		// endpoint's body could carry account/session detail — surfacing it into a public CR
		// Condition/Event is an information leak. Use a fixed, classified message and drain the
		// body for connection reuse (#222 review).
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, &RateLimitError{
			RetryAfter: parseRetryAfter(resp.Header),
			StatusCode: resp.StatusCode,
			Snippet:    spaceTrackRateLimitMsg,
		}

	case http.StatusInternalServerError:
		// Space-Track signals a query-rate-limit violation with HTTP 500 and a body
		// containing "violated your query rate limit" — NOT 429. Only that specific
		// 500 is a rate limit; any other 500 is a genuine server error. I-19b.
		// The authenticated body is inspected but never reflected into the CR (#222 review).
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		if limited := rateLimited(resp, body); limited != nil {
			return nil, limited
		}
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode, URL: gpURL}

	case http.StatusUnauthorized:
		_, _ = io.Copy(io.Discard, resp.Body)
		f.loggedIn = false
		// The status error is what remains if a fresh login gets the same answer.
		return nil, fmt.Errorf("%w: %w", errSessionExpired,
			&HTTPStatusError{StatusCode: resp.StatusCode, URL: gpURL})

	default:
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode, URL: gpURL}
	}
}
