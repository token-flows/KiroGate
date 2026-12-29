package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAccountInsights(t *testing.T) {
	ctx := context.Background()
	refreshes := 0
	s := testStore(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "oidc.us-west-2.amazonaws.com":
			refreshes++
			return reply(200, `{"accessToken":"private-access","idToken":"private-id","refreshToken":"private-rotated"}`), nil
		case "q.eu-central-1.amazonaws.com":
			q := r.URL.Query()
			if r.Method != "GET" || r.URL.Path != "/getUsageLimits" || q.Get("profileArn") != builderProfile || q.Get("origin") != "AI_EDITOR" || q.Get("resourceType") != "AGENTIC_REQUEST" || r.Header.Get("Authorization") != "Bearer private-access" {
				t.Fatal("wrong balance request or identity")
			}
			return reply(200, `{
				"subscriptionInfo":{"subscriptionTitle":"KIRO PRO"}, "nextDateReset":1800000000,
				"userInfo":{"email":"private-user"},
				"usageBreakdownList":[{"resourceType":"OTHER","usageLimit":5000},{
					"resourceType":"CREDIT", "nextDateReset":1900000000,
					"usageLimit":99,"usageLimitWithPrecision":100,"currentUsage":11,"currentUsageWithPrecision":10.5,
					"freeTrialInfo":{"freeTrialStatus":"ACTIVE","usageLimit":25,"currentUsage":2,"currentUsageWithPrecision":0,"freeTrialExpiry":1800000001},
					"bonuses":[{"status":"EXPIRED","usageLimit":10,"expiresAt":100},
						{"status":"ACTIVE","usageLimit":5,"currentUsage":1.25,"expiresAt":1800000002}]
				}]
			}`), nil
		case "management.eu-central-1.kiro.dev":
			var body map[string]string
			if r.Method != "POST" || r.URL.Query().Get("origin") != "KIRO_CLI" || r.Header.Get("Content-Type") != "application/x-amz-json-1.0" || r.Header.Get("X-Amz-Target") != "AmazonCodeWhispererService.ListAvailableModels" || r.Header.Get("Authorization") != "Bearer private-id" || json.NewDecoder(r.Body).Decode(&body) != nil || body["origin"] != "KIRO_CLI" || body["profileArn"] != builderProfile {
				t.Fatal("wrong model catalog request or identity")
			}
			return reply(200, `{"models":[
				{"modelId":"m1","modelName":"One","rateMultiplier":1.3,"supportedInputTypes":["TEXT",null,{},1,"IMAGE"],"tokenLimits":{"maxInputTokens":1000000,"maxOutputTokens":64000},"extra":"private-field"},
				{"modelId":"m2","rateMultiplier":0},{"modelId":"m3"}
			]}`), nil
		default:
			t.Fatal("unexpected account service")
			return nil, nil
		}
	})
	if err := s.add(credential{RefreshToken: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := s.add(credential{Token: Token{ProfileARN: builderProfile}, ClientID: "client", ClientSecret: "private-client", Region: "us-west-2", APIRegion: "eu-central-1", RefreshToken: "private-old"}); err != nil {
		t.Fatal(err)
	}
	active, rows := s.List()
	id := rows[1].ID
	b, err := s.Balance(ctx, id)
	if err != nil || b.SubscriptionTitle != "KIRO PRO" || b.UsageLimit != 130 || b.CurrentUsage != 11.75 || b.Remaining != 118.25 || b.NextResetAt != 1800000000 || !slices.Equal(b.Expirations, []CreditExpiry{{"trial", 25, 1800000001}, {"bonus", 3.75, 1800000002}}) {
		t.Fatalf("balance: %+v, %v", b, err)
	}
	catalog, err := s.Models(ctx, id)
	if err != nil || len(catalog.Models) != 3 {
		t.Fatalf("catalog: %+v, %v", catalog, err)
	}
	m := catalog.Models[0]
	if m.ID != "m1" || m.Name != "One" || m.RateMultiplier == nil || *m.RateMultiplier != 1.3 || !slices.Equal(m.SupportedInputTypes, []string{"TEXT", "IMAGE"}) || m.TokenLimits.MaxInputTokens != 1000000 || m.TokenLimits.MaxOutputTokens != 64000 {
		t.Fatalf("model details: %+v", m)
	}
	if catalog.Models[1].RateMultiplier == nil || *catalog.Models[1].RateMultiplier != 0 || catalog.Models[2].RateMultiplier != nil {
		t.Fatal("zero and missing rates must be distinct")
	}
	after, rows := s.List()
	if active != after || refreshes != 1 || rows[1].ExpiresAt == nil || !rows[1].ExpiresAt.Equal(b.TokenExpiresAt) || b.TokenExpiresAt.Before(time.Now()) {
		t.Fatal("query changed the active account, repeated a refresh, or reported a stale expiry")
	}
	data, err := json.Marshal([]any{rows, b, catalog})
	if err != nil || strings.Contains(string(data), "private-") {
		t.Fatal("admin response contains private data")
	}
}

func TestBalanceFallbackAndMissingQuota(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"usageBreakdownList":[{"usageLimit":1,"currentUsage":2,"nextDateReset":123,"freeTrialInfo":{"freeTrialStatus":"EXPIRED","usageLimit":50}}]}`, true},
		{`{}`, false}, {`{"usageBreakdownList":[{}]}`, false},
		{`{"usageBreakdownList":[{"resourceType":"OTHER","usageLimit":500}]}`, false},
	} {
		var u usageLimits
		if err := json.Unmarshal([]byte(tc.body), &u); err != nil {
			t.Fatal(err)
		}
		b, err := u.balance()
		if (err == nil) != tc.ok || tc.ok && (b.NextResetAt != 123 || b.Remaining != 0 || b.CurrentUsage != 2 || b.UsageLimit != 1) {
			t.Errorf("unexpected balance for %s: %+v, %v", tc.body, b, err)
		}
	}
}

func TestInsightsErrorsArePrivate(t *testing.T) {
	calls := 0
	s := testStore(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("TokenType") != "EXTERNAL_IDP" || r.Header.Get("Authorization") != "Bearer private-token" {
			t.Fatal("missing external IdP headers")
		}
		if r.Method == "GET" {
			resp := reply(307, `{"error":"private-error"}`)
			resp.Header.Set("Location", "https://example.org/private-redirect")
			return resp, nil
		}
		return nil, errors.New("private-error")
	})
	if err := s.add(credential{Token: Token{AuthMethod: "external_idp", AccessToken: "private-token", ExpiresAt: time.Now().Add(time.Hour)}, RefreshToken: "private-refresh"}); err != nil {
		t.Fatal(err)
	}
	id, _ := s.List()
	_, bErr := s.Balance(context.Background(), id)
	_, mErr := s.Models(context.Background(), id)
	if calls != 2 || bErr == nil || mErr == nil || strings.Contains(bErr.Error()+mErr.Error(), "private-") {
		t.Fatal("unexpected redirect, missing error or sensitive error details")
	}
}
