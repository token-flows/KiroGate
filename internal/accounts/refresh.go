package accounts

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	appID     = regexp.MustCompile(`(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	entraBase = regexp.MustCompile(`^https://(login\.microsoftonline\.(com|us)|login\.partner\.microsoftonline\.cn)/[a-z0-9][a-z0-9.-]{0,251}[a-z0-9]$`)
	kiroScope = regexp.MustCompile(`^codewhisperer:(completions|analysis|conversations|transformations|taskassist)$`)
)

const tokenPath = "/oauth2/v2.0/token"

// Only tenant-specific Microsoft endpoints may receive Entra credentials.
// Parse by an anchored allowlist, not by suffix-matching a URL's hostname.
func (c *credential) configureEntra(in input) error {
	if !appID.MatchString(c.ClientID) || c.ClientSecret != "" || c.ProfileARN == "" {
		return errors.New("Entra 需要应用 clientId、profileArn，且不能带 clientSecret")
	}
	endpoint := strings.TrimRight(strings.ToLower(strings.TrimSpace(in.TokenEndpoint)), "/")
	issuer := strings.TrimRight(strings.ToLower(strings.TrimSpace(in.IssuerURL)), "/")
	if issuer != "" {
		base, ok := strings.CutSuffix(issuer, "/v2.0")
		if !ok || (endpoint != "" && endpoint != base+tokenPath) {
			return errors.New("Entra issuerUrl 与 tokenEndpoint 不匹配")
		}
		endpoint = base + tokenPath
	}
	base, ok := strings.CutSuffix(endpoint, tokenPath)
	if !ok || !entraBase.MatchString(base) || strings.Contains(base, "..") {
		return errors.New("Entra 登录端点不正确")
	}
	var scopes string
	if json.Unmarshal(in.Scopes, &scopes) != nil {
		var list []string
		if json.Unmarshal(in.Scopes, &list) != nil {
			return errors.New("Entra 需要 scopes 字符串或字符串数组")
		}
		scopes = strings.Join(list, " ")
	}
	offline, resource := false, false
	for _, scope := range strings.Fields(scopes) {
		switch scope {
		case "offline_access":
			offline = true
		case "openid", "profile", "email":
		default:
			name, ok := strings.CutPrefix(scope, "api://"+c.ClientID+"/")
			if !ok || !kiroScope.MatchString(name) {
				return errors.New("Entra scopes 与应用不匹配")
			}
			resource = true
		}
	}
	if !offline || !resource {
		return errors.New("Entra scopes 需要 offline_access 和 Kiro 资源权限")
	}
	c.TokenEndpoint, c.Scopes = endpoint, scopes
	c.Provider, c.AuthMethod = "ExternalIdp", "external_idp"
	return nil
}

// Never forward a redirect, raw response body, or transport error to the admin
// UI: all of them can contain credentials.
func (s *Store) post(ctx context.Context, endpoint, contentType string, body []byte, bearer string, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("认证请求格式不正确")
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return errors.New("无法连接认证服务，请检查网络和区域")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusBadRequest && bearer == "" {
			var failure struct{ Error string }
			if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&failure) == nil && failure.Error == "invalid_grant" {
				return ErrRevoked
			}
		}
		return fmt.Errorf("认证服务返回 HTTP %d，请检查凭据和区域", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || json.Unmarshal(data, result) != nil {
		return errors.New("认证响应格式不正确")
	}
	return nil
}

func (s *Store) refresh(ctx context.Context, c *credential) error {
	// Revalidate destinations read from disk as well as newly imported values.
	if !regionPattern.MatchString(c.Region) {
		return errors.New("认证区域不正确")
	}
	var token struct {
		AccessToken, RefreshToken, ProfileARN, IDToken string
		ExpiresIn                                      int64
	}
	if c.AuthMethod == "external_idp" {
		base, ok := strings.CutSuffix(c.TokenEndpoint, tokenPath)
		if !ok || !entraBase.MatchString(base) {
			return errors.New("Entra 登录端点不正确")
		}
		form := url.Values{"grant_type": {"refresh_token"}, "client_id": {c.ClientID}, "refresh_token": {c.RefreshToken}, "scope": {c.Scopes}}
		var reply struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			ExpiresIn    int64  `json:"expires_in"`
		}
		if err := s.post(ctx, c.TokenEndpoint, "application/x-www-form-urlencoded", []byte(form.Encode()), "", &reply); err != nil {
			return err
		}
		token.AccessToken, token.RefreshToken, token.ExpiresIn = reply.AccessToken, reply.RefreshToken, reply.ExpiresIn
	} else {
		endpoint := "https://prod." + c.Region + ".auth.desktop.kiro.dev/refreshToken"
		payload := map[string]string{"refreshToken": c.RefreshToken}
		if c.ClientID != "" {
			endpoint = "https://oidc." + c.Region + ".amazonaws.com/token"
			payload["clientId"], payload["clientSecret"], payload["grantType"] = c.ClientID, c.ClientSecret, "refresh_token"
		}
		body, _ := json.Marshal(payload)
		if err := s.post(ctx, endpoint, "application/json", body, "", &token); err != nil {
			return err
		}
	}
	if token.ExpiresIn == 0 {
		token.ExpiresIn = 3600
	}
	if strings.TrimSpace(token.AccessToken) == "" || token.ExpiresIn <= 180 || token.ExpiresIn > 365*86400 {
		return errors.New("认证服务未返回有效的访问令牌")
	}
	c.AccessToken = token.AccessToken
	if c.ClientSecret != "" {
		c.IDToken = token.IDToken
	}
	c.ExpiresAt = time.Now().UTC().Add(time.Duration(token.ExpiresIn) * time.Second)
	c.RefreshToken = cmp.Or(token.RefreshToken, c.RefreshToken)
	if profilePattern.MatchString(token.ProfileARN) {
		c.ProfileARN = token.ProfileARN
	}
	if c.Provider == "Enterprise" && (c.ProfileARN == "" || c.ProfileARN == builderProfile) {
		return s.discoverProfile(ctx, c)
	}
	return nil
}

func (s *Store) discoverProfile(ctx context.Context, c *credential) error {
	region := "us-east-1"
	if strings.HasPrefix(cmp.Or(c.APIRegion, c.Region), "eu-") {
		region = "eu-central-1"
	}
	var result struct {
		Profiles []struct{ ARN, ProfileARN string }
	}
	endpoint := "https://codewhisperer." + region + ".amazonaws.com/ListAvailableProfiles"
	if s.post(ctx, endpoint, "application/json", []byte(`{}`), c.AccessToken, &result) == nil {
		for _, profile := range result.Profiles {
			if arn := cmp.Or(profile.ARN, profile.ProfileARN); profilePattern.MatchString(arn) {
				c.ProfileARN = arn
				return nil
			}
		}
	}
	return errors.New("未找到企业账号的配置，请在 JSON 中指定 profileArn")
}
