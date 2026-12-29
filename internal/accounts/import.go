// Package accounts manages Kiro credentials for client-owned ACP authentication.
package accounts

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

const (
	builderProfile = "arn:aws:codewhisperer:us-east-1:638616132270:profile/AAAACCCCXXXX"
	socialProfile  = "arn:aws:codewhisperer:us-east-1:699475941385:profile/EHGA3GRVQMUK"
)

var (
	regionPattern  = regexp.MustCompile(`^[a-z]{2}(-[a-z]+){1,3}-[0-9]{1,2}$`)
	profilePattern = regexp.MustCompile(`^arn:aws:codewhisperer:[a-z0-9-]+:[0-9]{12}:profile/[A-Za-z0-9_-]+$`)
)

// Only import fields used for authentication. Never trust an exported access
// token, expiry, internal ID, or a claim that verification already succeeded.
type input struct {
	Email, Nickname, Idp, Provider, AuthMethod         string
	RefreshToken, ClientID, ClientSecret, ClientIDHash string
	Region, AuthRegion, APIRegion, ProfileARN          string
	TokenEndpoint, IssuerURL                           string
	Disabled                                           bool
	Priority, MaxRPM                                   uint32
	ReservePercent, ReserveCredits                     float64
	Credentials, Scopes                                json.RawMessage
}

func parseInput(raw json.RawMessage) (credential, error) {
	var in input
	if json.Unmarshal(raw, &in) != nil {
		return credential{}, errors.New("账号字段格式不正确")
	}
	if in.Credentials != nil {
		outer := in
		in = input{}
		if json.Unmarshal(outer.Credentials, &in) != nil {
			return credential{}, errors.New("credentials 应为对象")
		}
		in.Email = cmp.Or(outer.Email, in.Email)
		in.Nickname = cmp.Or(outer.Nickname, in.Nickname)
		in.Provider = cmp.Or(in.Provider, outer.Idp, outer.Provider)
		in.ProfileARN = cmp.Or(in.ProfileARN, outer.ProfileARN)
		in.Disabled = in.Disabled || outer.Disabled
		in.Priority, in.MaxRPM = cmp.Or(outer.Priority, in.Priority), cmp.Or(outer.MaxRPM, in.MaxRPM)
		in.ReservePercent = cmp.Or(outer.ReservePercent, in.ReservePercent)
		in.ReserveCredits = cmp.Or(outer.ReserveCredits, in.ReserveCredits)
	}
	c := credential{
		Policy: Policy{Priority: in.Priority, MaxRPM: in.MaxRPM, ReservePercent: in.ReservePercent, ReserveCredits: in.ReserveCredits},
		Email:  strings.TrimSpace(in.Email), Nickname: strings.TrimSpace(in.Nickname),
		RefreshToken: strings.TrimSpace(in.RefreshToken), ClientID: strings.TrimSpace(in.ClientID),
		ClientSecret: strings.TrimSpace(in.ClientSecret),
		Region:       cmp.Or(strings.TrimSpace(in.AuthRegion), strings.TrimSpace(in.Region), "us-east-1"),
		APIRegion:    strings.TrimSpace(in.APIRegion),
	}
	c.ProfileARN = strings.TrimSpace(in.ProfileARN)
	switch {
	case !c.Policy.valid():
		return c, ErrPolicy
	case in.Disabled:
		return c, errors.New("账号已禁用，请确认后再导入")
	case c.RefreshToken == "" || strings.Contains(c.RefreshToken, "...") || strings.ContainsAny(c.RefreshToken, " \t\r\n"):
		return c, errors.New("缺少完整的 refreshToken")
	case !regionPattern.MatchString(c.Region) || (c.APIRegion != "" && !regionPattern.MatchString(c.APIRegion)):
		return c, errors.New("区域格式不正确")
	case c.ProfileARN != "" && !profilePattern.MatchString(c.ProfileARN):
		return c, errors.New("profileArn 格式不正确")
	}
	method := strings.ToLower(strings.TrimSpace(in.AuthMethod))
	provider := strings.ToLower(strings.TrimSpace(cmp.Or(in.Provider, in.Idp)))
	switch method {
	case "external_idp", "external-idp", "azuread", "azure_ad", "entraid":
		err := c.configureEntra(in)
		return c, err
	case "idc", "iam", "builder-id", "builder_id", "builderid", "enterprise":
		// These methods always require the IdC client pair below.
	case "", "social", "google", "github":
		if (in.TokenEndpoint != "" || in.IssuerURL != "") && c.ClientSecret == "" {
			err := c.configureEntra(in)
			return c, err
		}
		if c.ClientID == "" && c.ClientSecret == "" {
			switch cmp.Or(provider, method) {
			case "google":
				c.Provider = "Google"
			case "github":
				c.Provider = "Github"
			case "builderid", "builder_id", "builder-id":
				if method != "social" {
					return c, errors.New("Builder ID 需要 clientId 和 clientSecret")
				}
				c.Provider = "BuilderId"
			case "", "social":
				if in.ClientIDHash != "" && method == "" {
					return c, errors.New("请同时选择匹配的 IdC 客户端 JSON 文件")
				}
			default:
				return c, errors.New("不支持的 Social 登录来源")
			}
			c.ProfileARN = cmp.Or(c.ProfileARN, socialProfile)
			return c, nil
		}
	default:
		return c, errors.New("不支持的 authMethod")
	}
	if c.ClientID == "" || c.ClientSecret == "" {
		return c, errors.New("IdC 需要 clientId 和 clientSecret")
	}
	if provider == "enterprise" || method == "enterprise" || (c.ProfileARN != "" && c.ProfileARN != builderProfile) {
		c.Provider = "Enterprise"
	} else {
		c.Provider, c.ProfileARN = "BuilderId", builderProfile
	}
	return c, nil
}

func items(data []byte) ([]json.RawMessage, error) {
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	var rows []json.RawMessage
	var wrapper struct{ Accounts json.RawMessage }
	switch {
	case len(data) == 0:
	case data[0] == '[':
		if json.Unmarshal(data, &rows) != nil {
			return nil, errors.New("JSON 数组格式不正确")
		}
	case data[0] == '{' && json.Unmarshal(data, &wrapper) == nil:
		if wrapper.Accounts == nil {
			rows = []json.RawMessage{data}
		} else if json.Unmarshal(wrapper.Accounts, &rows) != nil {
			return nil, errors.New("accounts 应为数组")
		}
	default:
		return nil, errors.New("请提供 JSON 账号对象、数组或 KAM 导出文件")
	}
	if len(rows) == 0 || len(rows) > 100 {
		return nil, errors.New("每次请导入 1 至 100 个账号")
	}
	return rows, nil
}

type ImportResult struct {
	Index   int    `json:"index"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// Import verifies and commits one row at a time. Persist successful rotations
// immediately, even when a later row fails or the client disconnects.
func (s *Store) Import(ctx context.Context, data []byte) ([]ImportResult, error) {
	rows, err := items(data)
	if err != nil {
		return nil, err
	}
	s.importMu.Lock()
	defer s.importMu.Unlock()
	results := make([]ImportResult, 0, len(rows))
	for i, raw := range rows {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		status, err := s.importOne(ctx, raw)
		result := ImportResult{Index: i + 1, Status: status}
		if err != nil {
			result.Status, result.Message = "failed", err.Error()
		}
		results = append(results, result)
	}
	return results, nil
}

func (s *Store) importOne(ctx context.Context, raw json.RawMessage) (string, error) {
	c, err := parseInput(raw)
	if err != nil {
		return "", err
	}
	// The provider may rotate the refresh token. Keep the original fingerprint
	// to recognize a second import of the same file after a restart.
	hash := sha256.Sum256([]byte(c.RefreshToken))
	c.ImportHash = hex.EncodeToString(hash[:])
	if s.duplicate(c) {
		return "duplicate", nil
	}
	if err := s.refresh(ctx, &c); err != nil {
		return "", err
	}
	return "imported", s.add(c)
}
