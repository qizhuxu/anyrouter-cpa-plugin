package main

// New API v1.0.0 (the AnyRouter upgrade in 2026-11) moved the dashboard from a
// long-lived "session" cookie to short-lived bearer tokens. Accounts can carry
// either a personal access token ("nap_...", no rotation) or the HttpOnly
// "new_api_refresh" cookie the browser stores after login; the latter is
// exchanged for an access token here and rotated on every refresh. Both are
// persisted in the auth file so a plugin restart keeps working.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// refreshTokenCookie is the cookie New API sets after a successful login.
const refreshTokenCookie = "new_api_refresh"

type cachedAccessToken struct {
	token     string
	expiresAt time.Time
}

var accessTokenCache = struct {
	mu      sync.Mutex
	entries map[string]cachedAccessToken
}{entries: map[string]cachedAccessToken{}}

// refreshTokenValue extracts the new_api_refresh value from a pasted Cookie
// header. Anything else (a legacy session cookie, an acw cookie) yields "".
func refreshTokenValue(cookie string) string {
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, refreshTokenCookie+"=") {
			return strings.TrimSpace(strings.TrimPrefix(part, refreshTokenCookie+"="))
		}
	}
	return ""
}

// hasBearerCredential reports whether the account can authenticate with a
// bearer token at all (explicit access token or a refresh cookie).
func hasBearerCredential(account *Account) bool {
	if account == nil {
		return false
	}
	if strings.TrimSpace(account.File.AccessToken) != "" {
		return true
	}
	return refreshTokenValue(account.File.Cookie) != ""
}

func accessTokenCacheKey(account *Account, refresh string) string {
	sum := sha256.Sum256([]byte(refresh))
	return account.Name + "|" + hex.EncodeToString(sum[:8])
}

// bearerToken returns the Authorization value for one account. An empty string
// means "this account still authenticates with a legacy session cookie".
func (c *anyrouterClient) bearerToken(account *Account, force bool) (string, error) {
	if account == nil {
		return "", nil
	}
	if token := strings.TrimSpace(account.File.AccessToken); token != "" {
		return token, nil
	}
	refresh := refreshTokenValue(account.File.Cookie)
	if refresh == "" {
		return "", nil
	}
	key := accessTokenCacheKey(account, refresh)
	if !force {
		accessTokenCache.mu.Lock()
		entry, ok := accessTokenCache.entries[key]
		accessTokenCache.mu.Unlock()
		if ok && entry.token != "" && time.Now().Before(entry.expiresAt) {
			return entry.token, nil
		}
	}
	return c.refreshAccessToken(account, key, refresh)
}

// refreshAccessToken exchanges the refresh cookie for a dashboard access token.
// The upstream rotates the refresh cookie on every call, so the rotated value is
// written back to the auth file; otherwise the next restart would present a
// token the server already retired.
func (c *anyrouterClient) refreshAccessToken(account *Account, key, refresh string) (string, error) {
	base := account.effectiveBase(c.cfg)
	target := strings.TrimRight(base, "/") + "/api/user/auth/refresh"

	headers := http.Header{}
	headers.Set("user-agent", c.cfg.UserAgent)
	headers.Set("accept", "application/json, text/plain, */*")
	headers.Set("origin", base)
	headers.Set("referer", base+"/")
	headers.Set("cookie", refreshTokenCookie+"="+refresh)
	headers.Set("content-type", "application/json")

	resp, errDo := c.do(pluginapi.HTTPRequest{
		Method:  http.MethodPost,
		URL:     target,
		Headers: headers,
		Body:    []byte("{}"),
	}, account)
	if errDo != nil {
		return "", fmt.Errorf("刷新访问令牌失败: %w", errDo)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", fmt.Errorf("登录态已失效（HTTP %d）：请在浏览器重新登录 AnyRouter 后更新 Cookie 或访问令牌", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("刷新访问令牌返回 HTTP %d: %s", resp.StatusCode, truncate(extractUpstreamMessage(resp.Body), 200))
	}

	var payload struct {
		Success *bool  `json:"success"`
		Message string `json:"message"`
		Data    struct {
			AccessToken string `json:"access_token"`
			ExpiresAt   int64  `json:"access_expires_at"`
		} `json:"data"`
	}
	if errUnmarshal := json.Unmarshal(resp.Body, &payload); errUnmarshal != nil {
		return "", fmt.Errorf("刷新访问令牌响应不是 JSON: %s", truncate(string(resp.Body), 200))
	}
	token := strings.TrimSpace(payload.Data.AccessToken)
	if token == "" {
		message := strings.TrimSpace(payload.Message)
		if message == "" {
			message = truncate(string(resp.Body), 200)
		}
		return "", fmt.Errorf("刷新访问令牌失败: %s", message)
	}

	expiresAt := time.Now().Add(5 * time.Minute)
	if payload.Data.ExpiresAt > 0 {
		expiresAt = time.Unix(payload.Data.ExpiresAt, 0)
	}
	// Refresh a minute early so a token never expires mid-request.
	if time.Until(expiresAt) > time.Minute {
		expiresAt = expiresAt.Add(-time.Minute)
	}
	accessTokenCache.mu.Lock()
	accessTokenCache.entries[key] = cachedAccessToken{token: token, expiresAt: expiresAt}
	accessTokenCache.mu.Unlock()

	c.persistRotatedRefresh(account, resp.Headers)
	return token, nil
}

// persistRotatedRefresh stores the rotated new_api_refresh cookie back into the
// account file. Failure is logged but never fails the request: the token in
// memory still works until it expires.
func (c *anyrouterClient) persistRotatedRefresh(account *Account, headers http.Header) {
	if account == nil || headers == nil {
		return
	}
	rotated := ""
	for _, raw := range headers.Values("Set-Cookie") {
		for _, part := range strings.Split(raw, ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, refreshTokenCookie+"=") {
				if value := strings.TrimSpace(strings.TrimPrefix(part, refreshTokenCookie+"=")); value != "" {
					rotated = value
				}
			}
		}
	}
	if rotated == "" || rotated == refreshTokenValue(account.File.Cookie) {
		return
	}
	account.File.Cookie = replaceCookieValue(account.File.Cookie, refreshTokenCookie, rotated)
	if errSave := saveAccountFile(account.Name, account.File); errSave != nil {
		hostLogf("warn", "保存轮换后的登录 Cookie 失败: %v", errSave)
		return
	}
	hostLogf("info", "已保存轮换后的 %s Cookie", refreshTokenCookie)
}

// replaceCookieValue replaces one "k=v" pair inside a Cookie header, keeping the
// rest of the header intact and appending the pair when it is missing.
func replaceCookieValue(cookie, key, value string) string {
	pair := key + "=" + value
	parts := strings.Split(cookie, ";")
	replaced := false
	out := make([]string, 0, len(parts)+1)
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.HasPrefix(part, key+"=") {
			if !replaced {
				out = append(out, pair)
				replaced = true
			}
			continue
		}
		out = append(out, part)
	}
	if !replaced {
		out = append(out, pair)
	}
	return strings.Join(out, "; ")
}
