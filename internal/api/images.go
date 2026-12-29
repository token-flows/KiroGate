package api

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"kiroacp/internal/acp"
)

const (
	maxRequestBytes = 24 << 20
	maxImageBytes   = 10_000_000 - 1
	maxImageTotal   = 16 << 20
	maxImages       = 10
)

var errImageSize = errors.New("images must be under 10 MB each and at most 16 MiB combined")

// Check the actual numeric destination of each connection, including after DNS
// resolution and redirects. Never use environment proxies for untrusted URLs.
var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
}

func publicImageIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	// Only 2000::/3 is global IPv6 space. This also excludes NAT64 ranges.
	if ip.Is6() && ip.As16()[0]&0xe0 != 0x20 {
		return false
	}
	for _, network := range specialNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

var imageClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		DisableCompression: true, MaxResponseHeaderBytes: 64 << 10,
		IdleConnTimeout: 30 * time.Second, MaxIdleConns: 8,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			addr, err := netip.ParseAddrPort(address)
			if err != nil || !publicImageIP(addr.Addr()) {
				return errors.New("not a public image address")
			}
			return nil
		}}).DialContext,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return errors.New("too many image redirects")
		}
		req.Header.Del("Referer")
		return validateURL(req)
	},
}

func validateURL(req *http.Request) error {
	u := req.URL
	if u.User != nil || u.Hostname() == "" || u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") {
		return errors.New("only public HTTPS images on port 443 or Base64 image data URLs are supported")
	}
	return nil
}

func fetchImage(ctx context.Context, url string, limit int) ([]byte, error) {
	if len(url) > 8192 {
		return nil, errors.New("image URL too long")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errors.New("invalid image URL")
	}
	if err := validateURL(req); err != nil {
		return nil, err
	}
	resp, err := imageClient.Do(req)
	if err != nil {
		return nil, errors.New("cannot fetch public HTTPS image")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New("image server did not return HTTP 200")
	}
	if resp.ContentLength > int64(limit) {
		return nil, errImageSize
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, errors.New("cannot read image response")
	}
	return data, nil
}

func imageBlock(ctx context.Context, url string, budget *int) (acp.Block, error) {
	var block acp.Block
	var data []byte
	var declared string
	var err error
	limit := min(maxImageBytes, *budget)
	if strings.HasPrefix(url, "data:") {
		header, encoded, found := strings.Cut(url[5:], ",")
		var base64Encoded bool
		declared, base64Encoded = strings.CutSuffix(strings.ToLower(header), ";base64")
		if !found || !base64Encoded || declared == "" {
			return block, errors.New("expected a Base64 image data URL")
		}
		if declared == "image/jpg" {
			declared = "image/jpeg"
		}
		if len(encoded) > base64.StdEncoding.EncodedLen(limit) {
			return block, errImageSize
		}
		data, err = base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return block, errors.New("invalid Base64 image")
		}
	} else {
		data, err = fetchImage(ctx, url, limit)
		if err != nil {
			return block, err
		}
	}
	if len(data) > limit {
		return block, errImageSize
	}
	mime := http.DetectContentType(data)
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return block, errors.New("expected PNG, JPEG, GIF or WebP image data")
	}
	if declared != "" && declared != mime {
		return block, errors.New("image MIME type does not match its data")
	}
	*budget -= len(data)
	return acp.Block{Type: "image", MimeType: mime, Data: base64.StdEncoding.EncodeToString(data)}, nil
}
