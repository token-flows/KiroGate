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
	"slices"
	"strings"
	"time"
)

// Only these fields from the account services may leave the store. Expiries
// for credits and the access token have different lifecycles.
type Balance struct {
	SubscriptionTitle string         `json:"subscriptionTitle,omitempty"`
	CurrentUsage      float64        `json:"currentUsage"`
	UsageLimit        float64        `json:"usageLimit"`
	Remaining         float64        `json:"remaining"`
	NextResetAt       float64        `json:"nextResetAt,omitempty"`
	Expirations       []CreditExpiry `json:"expirations,omitempty"`
	TokenExpiresAt    time.Time      `json:"tokenExpiresAt"`
	Routing           *Status        `json:"routing,omitempty"`
}

type CreditExpiry struct {
	Kind      string  `json:"kind"`
	Remaining float64 `json:"remaining"`
	ExpiresAt float64 `json:"expiresAt"`
}

type creditUsage struct {
	UsageLimit                *float64
	UsageLimitWithPrecision   *float64
	CurrentUsage              float64
	CurrentUsageWithPrecision *float64
}

type usageLimits struct {
	SubscriptionInfo   struct{ SubscriptionTitle string }
	NextDateReset      float64
	UsageBreakdownList []struct {
		creditUsage
		ResourceType  string
		NextDateReset float64
		FreeTrialInfo struct {
			creditUsage
			FreeTrialStatus string
			FreeTrialExpiry float64
		}
		Bonuses []struct {
			creditUsage
			Status    string
			ExpiresAt float64
		}
	}
}

func (b *Balance) add(u creditUsage, kind string, expiresAt float64) bool {
	// A precise zero is meaningful, even if the rounded field is nonzero.
	limit := cmp.Or(u.UsageLimitWithPrecision, u.UsageLimit)
	if limit == nil {
		return false
	}
	used := max(0, *cmp.Or(u.CurrentUsageWithPrecision, &u.CurrentUsage))
	b.UsageLimit += max(0, *limit)
	b.CurrentUsage += used
	if expiresAt > 0 {
		b.Expirations = append(b.Expirations, CreditExpiry{kind, max(0, *limit-used), expiresAt})
	}
	return true
}

func (u usageLimits) balance() (Balance, error) {
	// Prefer an explicit credit record. Older responses omit resourceType.
	index := -1
	for i, item := range u.UsageBreakdownList {
		if item.ResourceType == "CREDIT" {
			index = i
			break
		}
		if index < 0 && (item.ResourceType == "" || item.ResourceType == "AGENTIC_REQUEST") {
			index = i
		}
	}
	if index < 0 {
		return Balance{}, errors.New("Kiro 未返回该账号的积分额度")
	}
	item := u.UsageBreakdownList[index]
	b := Balance{SubscriptionTitle: u.SubscriptionInfo.SubscriptionTitle, NextResetAt: cmp.Or(u.NextDateReset, item.NextDateReset)}
	hasQuota := b.add(item.creditUsage, "", 0)
	if trial := item.FreeTrialInfo; trial.FreeTrialStatus == "ACTIVE" {
		hasQuota = b.add(trial.creditUsage, "trial", trial.FreeTrialExpiry) || hasQuota
	}
	for _, bonus := range item.Bonuses {
		if bonus.Status == "ACTIVE" {
			hasQuota = b.add(bonus.creditUsage, "bonus", bonus.ExpiresAt) || hasQuota
		}
	}
	if !hasQuota {
		return Balance{}, errors.New("Kiro 未返回该账号的积分额度")
	}
	b.Remaining = max(0, b.UsageLimit-b.CurrentUsage)
	return b, nil
}

// Auth regions need not host Kiro's account APIs. Honor an explicit API
// region, otherwise use the same regional split as profile discovery.
func (c credential) serviceRegion() string {
	if c.APIRegion != "" {
		return c.APIRegion
	}
	if strings.HasPrefix(c.Region, "eu-") {
		return "eu-central-1"
	}
	return "us-east-1"
}

func (s *Store) accountQuery(req *http.Request, c credential, result any) error {
	bearer := c.AccessToken
	if req.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-amz-json-1.0")
		req.Header.Set("X-Amz-Target", "AmazonCodeWhispererService.ListAvailableModels")
		// IdC model discovery uses the ID token, whereas getUsageLimits
		// requires the original SSO access token.
		bearer = cmp.Or(c.IDToken, bearer)
	}
	if c.AuthMethod == "external_idp" {
		req.Header.Set("TokenType", "EXTERNAL_IDP")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return errors.New("无法连接 Kiro，请检查网络和区域")
	}
	defer resp.Body.Close()
	// Never expose response bodies, credentials or URLs in admin errors.
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Kiro 查询失败（HTTP %d）", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil || json.Unmarshal(data, result) != nil {
		return errors.New("Kiro 响应格式不正确")
	}
	return nil
}

func (s *Store) fetchBalance(ctx context.Context, id string) (Balance, error) {
	c, err := s.current(ctx, id)
	if err != nil {
		return Balance{}, err
	}
	region := c.serviceRegion()
	if !regionPattern.MatchString(region) {
		return Balance{}, errors.New("API 区域不正确")
	}
	params := url.Values{"origin": {"AI_EDITOR"}, "resourceType": {"AGENTIC_REQUEST"}}
	if c.ProfileARN != "" {
		params.Set("profileArn", c.ProfileARN)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://q."+region+".amazonaws.com/getUsageLimits?"+params.Encode(), nil)
	if err != nil {
		return Balance{}, errors.New("积分查询请求格式不正确")
	}
	var usage usageLimits
	if err := s.accountQuery(req, c, &usage); err != nil {
		return Balance{}, err
	}
	balance, err := usage.balance()
	balance.TokenExpiresAt = c.ExpiresAt
	return balance, err
}

// Ignore unknown modality entries rather than discarding every model's rate.
type inputTypes []string

func (types *inputTypes) UnmarshalJSON(data []byte) error {
	var values []any
	if err := json.Unmarshal(data, &values); err != nil {
		return err
	}
	for _, v := range values {
		if name, ok := v.(string); ok && name != "" {
			*types = append(*types, name)
		}
	}
	return nil
}

type Model struct {
	ID                  string     `json:"modelId"`
	Name                string     `json:"modelName,omitempty"`
	RateMultiplier      *float64   `json:"rateMultiplier"`
	SupportedInputTypes inputTypes `json:"supportedInputTypes,omitempty"`
	TokenLimits         struct {
		MaxInputTokens  int `json:"maxInputTokens,omitempty"`
		MaxOutputTokens int `json:"maxOutputTokens,omitempty"`
	} `json:"tokenLimits"`
}

type ModelCatalog struct {
	Models []Model `json:"models"`
}

func (s *Store) Models(ctx context.Context, id string) (ModelCatalog, error) {
	c, err := s.current(ctx, id)
	if err != nil {
		return ModelCatalog{}, err
	}
	region := c.serviceRegion()
	if !regionPattern.MatchString(region) {
		return ModelCatalog{}, errors.New("API 区域不正确")
	}
	params := map[string]string{"origin": "KIRO_CLI"}
	if c.ProfileARN != "" {
		params["profileArn"] = c.ProfileARN
	}
	body, _ := json.Marshal(params)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://management."+region+".kiro.dev/?origin=KIRO_CLI", bytes.NewReader(body))
	if err != nil {
		return ModelCatalog{}, errors.New("模型查询请求格式不正确")
	}
	var catalog ModelCatalog
	if err := s.accountQuery(req, c, &catalog); err != nil {
		return ModelCatalog{}, err
	}
	if catalog.Models == nil {
		return ModelCatalog{}, errors.New("Kiro 未返回模型列表")
	}
	catalog.Models = slices.DeleteFunc(catalog.Models, func(m Model) bool { return strings.TrimSpace(m.ID) == "" })
	ids := make([]string, 0, len(catalog.Models))
	for _, m := range catalog.Models {
		ids = append(ids, m.ID)
	}
	s.observeModels(id, ids, false)
	return catalog, nil
}
