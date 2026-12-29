package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func testStore(t *testing.T, fn transport) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "private", "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.client.Transport = fn
	return s
}

func TestImportAndSwitch(t *testing.T) {
	ctx := context.Background()
	var calls int
	s := testStore(t, func(r *http.Request) (*http.Response, error) {
		calls++
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		switch r.URL.String() {
		case "https://prod.us-east-1.auth.desktop.kiro.dev/refreshToken":
			if body["refreshToken"] != "secret-one" || len(body) != 1 {
				t.Fatal("unexpected Social payload")
			}
			return reply(200, `{"accessToken":"first","refreshToken":"rotated","expiresIn":3600}`), nil
		case "https://oidc.us-west-2.amazonaws.com/token":
			if body["refreshToken"] != "second" || body["clientId"] != "client" || body["clientSecret"] != "secret" || body["grantType"] != "refresh_token" {
				t.Fatal("unexpected IdC payload")
			}
			return reply(200, `{"accessToken":"second-access","idToken":"other","expiresIn":3600}`), nil
		}
		t.Fatal("unexpected endpoint")
		return nil, nil
	})
	if s.Session(ctx) != nil {
		t.Fatal("new store must leave CLI auth alone")
	}
	batch := `{"accounts":[
		{"email":"one@example.com","idp":"GitHub","credentials":{"refreshToken":" secret-one ","accessToken":"unverified","expiresAt":123}},
		null, {"refreshToken":"secret-one"}, {"refreshToken":"rotated"},
		{"email":"ONE@example.com","refreshToken":"not-used"},
		{"authMethod":"Builder-ID","refreshToken":"second","clientId":"client","clientSecret":"secret","authRegion":"us-west-2","region":"us-east-1"}
	]}`
	rows, err := s.Import(ctx, []byte(batch))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i, row := range rows {
		if row.Index != i+1 {
			t.Fatal("lost original row number")
		}
		got = append(got, row.Status)
	}
	if !slices.Equal(got, []string{"imported", "failed", "duplicate", "duplicate", "duplicate", "imported"}) || calls != 2 {
		t.Fatalf("rows=%+v calls=%d", rows, calls)
	}
	active, list := s.List()
	if len(list) != 2 || list[0].ID != active || list[0].Provider != "Github" || list[1].Provider != "BuilderId" {
		t.Fatalf("unexpected accounts %+v", list)
	}
	info, err := os.Stat(s.path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("insecure store: %v %v", info, err)
	}
	first := s.Session(ctx)
	if err := s.Activate(list[1].ID); err != nil {
		t.Fatal(err)
	}
	if token, err := first(); err != nil || token.AccessToken != "first" || token.ProfileARN != socialProfile {
		t.Fatal("existing session switched identity")
	}
	s, err = Open(s.path)
	if err != nil {
		t.Fatal(err)
	}
	second := s.Session(ctx)
	if token, err := second(); err != nil || token.AccessToken != "second-access" || token.ProfileARN != builderProfile {
		t.Fatal("selected account did not survive restart")
	}
	if err := s.Delete(list[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := second(); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleted identity still in use")
	}
	if active, _ := s.List(); active != list[0].ID {
		t.Fatal("deleting the preferred account should select a remaining account")
	}
	if err := s.Activate(list[1].ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("selected missing identity")
	}
	if err := s.Delete(list[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(s.path); err != nil {
		t.Fatal("empty store after deletion:", err)
	}
}

func TestConcurrentRefresh(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	s := testStore(t, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return reply(200, `{"accessToken":"new","refreshToken":"rotated","expiresIn":3600}`), nil
	})
	if err := s.add(credential{Region: "us-east-1", RefreshToken: "old", Token: Token{AccessToken: "stale", ExpiresAt: time.Now().Add(time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, err := s.Session(ctx)()
			if err != nil || token.AccessToken != "new" {
				t.Error("failed to refresh", err)
			}
		}()
	}
	wg.Wait()
	reopened, err := Open(s.path)
	if err != nil || calls.Load() != 1 || reopened.data.Accounts[0].RefreshToken != "rotated" {
		t.Fatal("refresh was repeated or not saved", err)
	}
}

func TestInvalidImport(t *testing.T) {
	s := testStore(t, func(r *http.Request) (*http.Response, error) { t.Fatal("invalid row sent to network"); return nil, nil })
	for _, raw := range []string{``, `[]`, `null`, `{"accounts":{}}`, `{} {}`, `[`, `[ ` + strings.Repeat(`{},`, 100) + `{}]`} {
		if _, err := s.Import(context.Background(), []byte(raw)); err == nil {
			t.Errorf("accepted invalid document: %s", raw)
		}
	}
	rows, err := s.Import(context.Background(), []byte(`[
		{"refreshToken":" "}, {"refreshToken":"secret","authMethod":"idc"},
		{"refreshToken":"secret","region":"us-east-1.example.org/"}, {"refreshToken":"secret","clientSecret":"secret"},
		{"refreshToken":"secret","clientIdHash":"bad"}, {"refreshToken":"secret","disabled":true},
		{"credentials":{"authMethod":"AzureAD","refreshToken":"secret","tokenEndpoint":"http://localhost"}},
		{"credentials":"secret"}, {"refreshToken":123}, {"authMethod":"unknown","refreshToken":"secret"}
	]`))
	if err != nil || len(rows) != 10 {
		t.Fatal("missing validation results", err)
	}
	for _, r := range rows {
		if r.Status != "failed" || r.Message == "" || strings.Contains(r.Message, "secret") {
			t.Errorf("bad error: %+v", r)
		}
	}
	if s.Session(context.Background()) != nil {
		t.Fatal("invalid import changed current account")
	}
}

func TestRefreshErrorIsPrivate(t *testing.T) {
	for _, code := range []int{200, 307, 401} {
		calls := 0
		s := testStore(t, func(r *http.Request) (*http.Response, error) {
			calls++
			resp := reply(code, `{"error":"sensitive"}`)
			resp.Header.Set("Location", "https://example.com/never-follow")
			return resp, nil
		})
		rows, err := s.Import(context.Background(), []byte(`{"refreshToken":"sensitive"}`))
		if err != nil || calls != 1 || rows[0].Status != "failed" || strings.Contains(rows[0].Message, "sensitive") {
			t.Fatalf("bad error for %d: %+v %v", code, rows, err)
		}
	}
}

func TestEnterpriseProfilesAndEntra(t *testing.T) {
	const arn = "arn:aws:codewhisperer:eu-central-1:123456789012:profile/EXAMPLE"
	const app = "ca761232-ed42-11ce-bacd-00aa0057b223"
	const base = "https://login.microsoftonline.com/example.onmicrosoft.com"
	s := testStore(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://oidc.us-east-1.amazonaws.com/token":
			return reply(200, `{"accessToken":"sso"}`), nil
		case "https://codewhisperer.eu-central-1.amazonaws.com/ListAvailableProfiles":
			if r.Header.Get("Authorization") != "Bearer sso" {
				t.Fatal("wrong profile discovery token")
			}
			return reply(200, `{"profiles":[{"arn":"`+arn+`"}]}`), nil
		case base + tokenPath:
			if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "entra" || r.FormValue("client_id") != app {
				t.Fatal("bad Entra form data")
			}
			return reply(200, `{"access_token":"entra-access","expires_in":3600,"refresh_token":"rotated"}`), nil
		}
		t.Fatal("unexpected endpoint")
		return nil, nil
	})
	entra := `{"authMethod":"external_idp","clientId":"` + app + `","refreshToken":"entra","issuerUrl":"` + base + `/v2.0","scopes":"offline_access api://` + app + `/codewhisperer:conversations","profileArn":"` + arn + `"}`
	rows, err := s.Import(context.Background(), []byte(`[{"provider":"Enterprise","authMethod":"IdC","clientId":"client","clientSecret":"secret","refreshToken":"oidc","apiRegion":"eu-central-1"},`+entra+`]`))
	if err != nil || rows[0].Status != "imported" || rows[1].Status != "imported" || s.data.Accounts[0].ProfileARN != arn || s.data.Accounts[1].AuthMethod != "external_idp" {
		t.Fatalf("enterprise: %+v %v", rows, err)
	}
	arrayScopes := strings.Replace(entra, `"offline_access api://`+app+`/codewhisperer:conversations"`, `["offline_access","api://`+app+`/codewhisperer:conversations"]`, 1)
	if c, err := parseInput([]byte(arrayScopes)); err != nil || c.Scopes != s.data.Accounts[1].Scopes {
		t.Error("Entra scope array not normalized", err)
	}
	for _, invalid := range []string{
		strings.Replace(entra, "microsoftonline.com/", "microsoftonline.com.example.org/", 1),
		strings.Replace(entra, "offline_access", "unrelated", 1),
		strings.Replace(entra, "issuerUrl", `tokenEndpoint":"`+base+`2`+tokenPath+`","issuerUrl`, 1),
	} {
		if _, err := parseInput([]byte(invalid)); err == nil {
			t.Error("accepted invalid Entra configuration")
		}
	}
}
