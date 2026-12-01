package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// hostHTTPResponseFull is hostHTTPResponse with arbitrary response headers, so a
// test can mimic the Set-Cookie rotation done by /api/user/auth/refresh.
func hostHTTPResponseFull(t *testing.T, status int, headers map[string][]string, body []byte) json.RawMessage {
	t.Helper()
	if headers == nil {
		headers = map[string][]string{}
	}
	if _, okContent := headers["content-type"]; !okContent {
		headers["content-type"] = []string{"application/json"}
	}
	raw, errMarshal := json.Marshal(map[string]any{
		"StatusCode": status,
		"Headers":    headers,
		"Body":       base64.StdEncoding.EncodeToString(body),
	})
	if errMarshal != nil {
		t.Fatalf("marshal host response: %v", errMarshal)
	}
	return raw
}

func TestRefreshTokenValueAndReplaceCookieValue(t *testing.T) {
	cookie := "acw_sc__v2=abc; new_api_refresh=old-token; session=legacy"
	if got := refreshTokenValue(cookie); got != "old-token" {
		t.Fatalf("refreshTokenValue = %q", got)
	}
	if got := refreshTokenValue("session=legacy"); got != "" {
		t.Fatalf("a legacy cookie must not be mistaken for a refresh token: %q", got)
	}

	replaced := replaceCookieValue(cookie, "new_api_refresh", "new-token")
	if !strings.Contains(replaced, "new_api_refresh=new-token") || strings.Contains(replaced, "old-token") {
		t.Fatalf("replaceCookieValue did not rotate the value: %q", replaced)
	}
	if !strings.Contains(replaced, "session=legacy") || !strings.Contains(replaced, "acw_sc__v2=abc") {
		t.Fatalf("replaceCookieValue dropped other cookies: %q", replaced)
	}

	appended := replaceCookieValue("session=legacy", "new_api_refresh", "n1")
	if appended != "session=legacy; new_api_refresh=n1" {
		t.Fatalf("replaceCookieValue append = %q", appended)
	}
}

func TestAuthKind(t *testing.T) {
	cases := []struct {
		name string
		file accountFile
		want string
	}{
		{"token wins", accountFile{Cookie: "new_api_refresh=x", AccessToken: "nap_1"}, "token"},
		{"refresh cookie", accountFile{Cookie: "acw_sc__v2=a; new_api_refresh=x"}, "refresh_cookie"},
		{"legacy session", accountFile{Cookie: "session=x"}, "session_cookie"},
		{"empty", accountFile{}, "none"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			account := &Account{Name: "kind.json", File: testCase.file}
			if got := account.authKind(); got != testCase.want {
				t.Fatalf("authKind = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestCheckinCandidatesFallsBackAcrossEndpointRename(t *testing.T) {
	account := &Account{Name: "c.json", File: accountFile{}}
	cfg := Config{CheckinURL: "https://anyrouter.top/api/user/checkin"}
	got := account.checkinCandidates(cfg)
	if len(got) != 2 || got[0] != cfg.CheckinURL || got[1] != "https://anyrouter.top/api/user/sign_in" {
		t.Fatalf("candidates = %v", got)
	}
	legacy := &Account{Name: "l.json", File: accountFile{CheckinURL: "https://anyrouter.top/api/user/sign_in"}}
	if got := legacy.checkinCandidates(cfg); len(got) != 2 || got[1] != "https://anyrouter.top/api/user/checkin" {
		t.Fatalf("legacy candidates = %v", got)
	}
	unknown := &Account{Name: "u.json", File: accountFile{CheckinURL: "https://mirror.example.com/custom/checkin"}}
	if got := unknown.checkinCandidates(cfg); len(got) != 1 {
		t.Fatalf("an unknown path must not be rewritten: %v", got)
	}
}

func TestBearerTokenRefreshesAndCaches(t *testing.T) {
	var mu sync.Mutex
	refreshCalls := 0
	stubHost(t, func(method string, payload any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			return json.RawMessage(`{"StatusCode":200}`), nil
		}
		request, okRequest := payload.(pluginapi.HTTPRequest)
		if !okRequest {
			t.Fatalf("unexpected payload type %T", payload)
		}
		if !strings.HasSuffix(request.URL, "/api/user/auth/refresh") {
			t.Fatalf("unexpected URL %s", request.URL)
		}
		if cookie := request.Headers.Get("cookie"); cookie != "new_api_refresh=cache-old" {
			t.Fatalf("refresh request cookie = %q", cookie)
		}
		mu.Lock()
		refreshCalls++
		mu.Unlock()
		return hostHTTPResponseFull(t, http.StatusOK, nil,
			[]byte(`{"success":true,"data":{"access_token":"tok-cache","access_expires_at":1893456000}}`)), nil
	})

	client := &anyrouterClient{cfg: Config{BaseURL: "https://cache.example.test", UserAgent: "test", Timeout: 5 * time.Second}}
	account := &Account{Name: "cache.json", File: accountFile{Cookie: "new_api_refresh=cache-old"}}

	token, errToken := client.bearerToken(account, false)
	if errToken != nil || token != "tok-cache" {
		t.Fatalf("bearerToken = %q, %v", token, errToken)
	}
	if _, errAgain := client.bearerToken(account, false); errAgain != nil {
		t.Fatalf("cached bearerToken: %v", errAgain)
	}
	mu.Lock()
	if refreshCalls != 1 {
		t.Fatalf("refresh calls = %d, want 1 (cached)", refreshCalls)
	}
	mu.Unlock()

	if _, errForce := client.bearerToken(account, true); errForce != nil {
		t.Fatalf("forced refresh: %v", errForce)
	}
	mu.Lock()
	if refreshCalls != 2 {
		t.Fatalf("refresh calls after force = %d, want 2", refreshCalls)
	}
	mu.Unlock()
}

func TestBearerTokenPrefersAccessToken(t *testing.T) {
	stubHost(t, func(method string, payload any) (json.RawMessage, error) {
		t.Fatalf("an account with an access token must not call the host: %s", method)
		return nil, nil
	})
	client := &anyrouterClient{cfg: Config{BaseURL: "https://x.example.test", Timeout: time.Second}}
	account := &Account{Name: "pat.json", File: accountFile{AccessToken: "nap_pat", Cookie: "new_api_refresh=x"}}
	token, errToken := client.bearerToken(account, false)
	if errToken != nil || token != "nap_pat" {
		t.Fatalf("bearerToken = %q, %v", token, errToken)
	}
}

// TestCheckinReplaysAfterTokenRefresh reproduces the v1.0.0 flow: the refresh
// cookie mints a token, the first check-in is rejected with 401 because that
// token expired, and the check-in is replayed with a freshly minted one.
func TestCheckinReplaysAfterTokenRefresh(t *testing.T) {
	var mu sync.Mutex
	authorizations := make([]string, 0, 2)
	refreshCalls := 0
	stubHost(t, func(method string, payload any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			return json.RawMessage(`{"StatusCode":200}`), nil
		}
		request, okRequest := payload.(pluginapi.HTTPRequest)
		if !okRequest {
			t.Fatalf("unexpected payload type %T", payload)
		}
		switch {
		case strings.HasSuffix(request.URL, "/api/user/auth/refresh"):
			mu.Lock()
			refreshCalls++
			call := refreshCalls
			mu.Unlock()
			token := "tok-first"
			if call > 1 {
				token = "tok-second"
			}
			return hostHTTPResponseFull(t, http.StatusOK, nil,
				[]byte(`{"success":true,"data":{"access_token":"`+token+`","access_expires_at":1893456000}}`)), nil
		case strings.HasSuffix(request.URL, "/api/user/checkin"):
			auth := request.Headers.Get("authorization")
			mu.Lock()
			authorizations = append(authorizations, auth)
			mu.Unlock()
			if auth == "Bearer tok-first" {
				return hostHTTPResponseFull(t, http.StatusUnauthorized, nil,
					[]byte(`{"success":false,"message":"Unauthorized, invalid access token"}`)), nil
			}
			return hostHTTPResponseFull(t, http.StatusOK, nil,
				[]byte(`{"success":true,"message":"Check-in successful","data":{"quota_awarded":12500000,"checkin_date":"2026-12-01"}}`)), nil
		}
		t.Fatalf("unexpected URL %s", request.URL)
		return nil, nil
	})

	client := &anyrouterClient{cfg: Config{
		BaseURL:    "https://replay.example.test",
		CheckinURL: "https://replay.example.test/api/user/checkin",
		UserAgent:  "test",
		Timeout:    5 * time.Second,
	}}
	account := &Account{Name: "replay.json", File: accountFile{Cookie: "new_api_refresh=replay-old"}}

	outcome := client.checkin(account)
	if outcome.Status != checkinSuccess || !outcome.OK {
		t.Fatalf("outcome = %+v", outcome)
	}
	if !strings.Contains(outcome.Message, "$25.00") {
		t.Fatalf("message = %q, want the $25 reward", outcome.Message)
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshCalls != 2 {
		t.Fatalf("refresh calls = %d", refreshCalls)
	}
	if len(authorizations) != 2 || authorizations[0] != "Bearer tok-first" || authorizations[1] != "Bearer tok-second" {
		t.Fatalf("authorizations = %v", authorizations)
	}
}

// TestCheckinFallsBackToLegacyPath covers a new deployment that still has the
// old endpoint (or a mirror): the new path answers 404, the legacy one is used.
func TestCheckinFallsBackToLegacyPath(t *testing.T) {
	var mu sync.Mutex
	urls := make([]string, 0, 2)
	stubHost(t, func(method string, payload any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			return json.RawMessage(`{"StatusCode":200}`), nil
		}
		request, okRequest := payload.(pluginapi.HTTPRequest)
		if !okRequest {
			t.Fatalf("unexpected payload type %T", payload)
		}
		mu.Lock()
		urls = append(urls, request.URL)
		mu.Unlock()
		if strings.HasSuffix(request.URL, "/api/user/checkin") {
			return hostHTTPResponseFull(t, http.StatusNotFound, nil,
				[]byte(`{"error":{"message":"Invalid URL (POST /api/user/checkin)"}}`)), nil
		}
		return hostHTTPResponseFull(t, http.StatusOK, nil, []byte(`{"success":true,"message":""}`)), nil
	})

	client := &anyrouterClient{cfg: Config{
		BaseURL:    "https://fallback.example.test",
		CheckinURL: "https://fallback.example.test/api/user/checkin",
		UserAgent:  "test",
		Timeout:    5 * time.Second,
	}}
	account := &Account{Name: "fallback.json", File: accountFile{Cookie: "session=legacy"}}

	outcome := client.checkin(account)
	if outcome.Status != checkinAlready || !outcome.OK {
		t.Fatalf("outcome = %+v", outcome)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(urls) != 2 || !strings.HasSuffix(urls[0], "/api/user/checkin") || !strings.HasSuffix(urls[1], "/api/user/sign_in") {
		t.Fatalf("urls = %v", urls)
	}
}

func TestClassifySignInNewAPI(t *testing.T) {
	fresh := classifySignIn(http.StatusOK, []byte(`{"success":true,"message":"Check-in successful","data":{"quota_awarded":12500000,"checkin_date":"2026-12-01"}}`))
	if fresh.Status != checkinSuccess || !fresh.OK || !strings.Contains(fresh.Message, "$25.00") {
		t.Fatalf("fresh = %+v", fresh)
	}
	already := classifySignIn(http.StatusOK, []byte(`{"success":false,"message":"Already checked in today"}`))
	if already.Status != checkinAlready || !already.OK || already.Message != "今日已签到" {
		t.Fatalf("already = %+v", already)
	}
	legacyAlready := classifySignIn(http.StatusOK, []byte(`{"success":true,"message":""}`))
	if legacyAlready.Status != checkinAlready || !legacyAlready.OK {
		t.Fatalf("legacy already = %+v", legacyAlready)
	}
	disabled := classifySignIn(http.StatusOK, []byte(`{"success":false,"message":"Check-in feature is not enabled"}`))
	if disabled.Status != checkinFailed || disabled.OK {
		t.Fatalf("disabled = %+v", disabled)
	}
}
