package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Product photos come from Bazon product cards (pictures_urls) as URLs and are
// uploaded to the chat as images through the Vibe files endpoint. The fetcher
// is deliberately strict:
//
//   - HTTPS only, with no credentials and no non-default port in production;
//   - host must be in the explicit PHOTO_ALLOWED_HOSTS allowlist;
//   - path must match the configured PHOTO_ALLOWED_PATH_PREFIXES when set;
//   - every redirect is re-validated and the chain is bounded;
//   - only public IP addresses after DNS resolution (no loopback/private/
//     link-local targets);
//   - bounded size, timeout, image/* Content-Type and image magic bytes.
//
// That keeps a URL carried by an external API from becoming an SSRF/upload
// primitive. Raw URLs (which may carry query signatures) never appear in logs
// or returned errors.
const (
	defaultPhotoTimeout    = 15 * time.Second
	maxPhotoURLLength      = 2048
	maxPhotoRedirects      = 3
	maxPhotoContentTypeLen = 128
)

// FetchedPhoto is a validated image ready to be uploaded to the chat.
type FetchedPhoto struct {
	Data        []byte
	Ext         string
	ContentType string
}

// PhotoFetcher downloads product images safely.
type PhotoFetcher struct {
	MaxBytes            int64
	Timeout             time.Duration
	AllowedHosts        []string
	AllowedPathPrefixes []string
	client              *http.Client

	// allowLoopback and testTLSConfig are set only by tests that need a local
	// httptest TLS photo server. Production code never enables them.
	allowLoopback bool
	testTLSConfig *tls.Config
}

var blockedPhotoCIDRs = mustParseCIDRs(
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"255.255.255.255/32",
	"2001:db8::/32",
	"fec0::/10",
)

func mustParseCIDRs(list ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(list))
	for _, s := range list {
		_, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			panic("bad CIDR " + s + ": " + err.Error())
		}
		out = append(out, ipnet)
	}
	return out
}

// NewPhotoFetcher builds a fetcher with the given per-image byte limit. It has
// an empty host allowlist, so it fails closed until configured explicitly via
// NewPhotoFetcherConfigured.
func NewPhotoFetcher(maxBytes int64) *PhotoFetcher {
	return NewPhotoFetcherConfigured(maxBytes, nil, nil)
}

// NewPhotoFetcherConfigured builds a fetcher with an explicit host allowlist
// and optional path-prefix allowlist. Hosts are matched case-insensitively and
// exactly (no wildcards).
func NewPhotoFetcherConfigured(maxBytes int64, allowedHosts, allowedPathPrefixes []string) *PhotoFetcher {
	if maxBytes <= 0 {
		maxBytes = defaultPhotoMaxBytes
	}
	f := &PhotoFetcher{
		MaxBytes: maxBytes,
		Timeout:  defaultPhotoTimeout,
	}
	seenHosts := make(map[string]struct{}, len(allowedHosts))
	for _, h := range allowedHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if _, dup := seenHosts[h]; dup {
			continue
		}
		seenHosts[h] = struct{}{}
		f.AllowedHosts = append(f.AllowedHosts, h)
	}
	for _, p := range allowedPathPrefixes {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		f.AllowedPathPrefixes = append(f.AllowedPathPrefixes, p)
	}
	f.rebuildClient()
	return f
}

func (f *PhotoFetcher) rebuildClient() {
	if f.Timeout <= 0 {
		f.Timeout = defaultPhotoTimeout
	}
	transport := &http.Transport{
		// Never use environment proxies: the dialer must validate the real
		// destination IP itself.
		Proxy:                  nil,
		DialContext:            f.dialContext,
		DisableKeepAlives:      true,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  f.Timeout,
		MaxResponseHeaderBytes: 64 << 10,
	}
	if f.testTLSConfig != nil {
		transport.TLSClientConfig = f.testTLSConfig.Clone()
		if transport.TLSClientConfig.MinVersion == 0 {
			transport.TLSClientConfig.MinVersion = tls.VersionTLS12
		}
	} else {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	f.client = &http.Client{
		Transport: transport,
		Timeout:   f.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxPhotoRedirects {
				return errors.New("too many redirects")
			}
			if err := f.validatePhotoURL(req.URL); err != nil {
				return err
			}
			return nil
		},
	}
}

func (f *PhotoFetcher) hostAllowed(host string) bool {
	if f == nil || len(f.AllowedHosts) == 0 {
		return false
	}
	for _, allowed := range f.AllowedHosts {
		if host == allowed {
			return true
		}
	}
	return false
}

func (f *PhotoFetcher) pathAllowed(u *url.URL) bool {
	if u == nil {
		return false
	}
	path := u.Path
	if path == "" {
		path = "/"
	}
	if strings.ContainsAny(path, "\\\x00") {
		return false
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == ".." || seg == "." {
			return false
		}
		for _, r := range seg {
			if r < 0x20 {
				return false
			}
		}
	}
	if len(f.AllowedPathPrefixes) == 0 {
		return true
	}
	for _, prefix := range f.AllowedPathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// validatePhotoURL checks scheme, credentials, port policy, explicit host
// allowlist and path prefix allowlist. Errors are generic and never contain
// the raw URL or its host.
func (f *PhotoFetcher) validatePhotoURL(u *url.URL) error {
	if f == nil || u == nil {
		return errors.New("photo URL is invalid")
	}
	if u.Opaque != "" {
		return errors.New("photo URL must be absolute")
	}
	if strings.ToLower(u.Scheme) != "https" {
		return errors.New("photo URL scheme must be https")
	}
	if u.User != nil {
		return errors.New("photo URL must not contain credentials")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.TrimSpace(host) != host || strings.HasSuffix(host, ".") {
		return errors.New("photo URL has no valid host")
	}
	if port := u.Port(); port != "" && port != "443" && !f.allowLoopback {
		return errors.New("photo URL must use the default https port")
	}
	if !f.hostAllowed(host) {
		return errors.New("photo URL host is not in PHOTO_ALLOWED_HOSTS")
	}
	if !f.pathAllowed(u) {
		return errors.New("photo URL path is not in PHOTO_ALLOWED_PATH_PREFIXES")
	}
	return nil
}

func (f *PhotoFetcher) ipAllowed(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() {
		return f.allowLoopback
	}
	if f.allowLoopback && ip.IsUnspecified() {
		return false
	}
	if ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if !ip.IsGlobalUnicast() {
		return false
	}
	for _, cidr := range blockedPhotoCIDRs {
		if cidr.Contains(ip) {
			return false
		}
	}
	return true
}

func (f *PhotoFetcher) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, errors.New("photo host address is invalid")
	}
	if !f.allowLoopback && port != "443" {
		return nil, errors.New("photo host port is not allowed")
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, errors.New("photo host resolution failed")
	}
	// Every resolved address must be public: a mixed public/private answer is
	// rejected instead of picking the convenient one.
	var allowed []net.IP
	for _, ip := range ips {
		if !f.ipAllowed(ip.IP) {
			return nil, errors.New("photo host resolves to a non-public address")
		}
		allowed = append(allowed, ip.IP)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var lastErr error
	for _, ip := range allowed {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("photo host is unreachable")
	}
	return nil, lastErr
}

// Fetch downloads and validates one image. Errors never include the raw URL,
// which can carry signed query parameters.
func (f *PhotoFetcher) Fetch(ctx context.Context, raw string) (FetchedPhoto, error) {
	if f == nil || f.client == nil {
		return FetchedPhoto{}, errors.New("photo fetcher is not configured")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxPhotoURLLength || strings.ContainsAny(raw, " \t\r\n") {
		return FetchedPhoto{}, errors.New("photo download: invalid image URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return FetchedPhoto{}, errors.New("photo download: invalid image URL")
	}
	if err := f.validatePhotoURL(u); err != nil {
		return FetchedPhoto{}, errors.New("photo download: " + err.Error())
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return FetchedPhoto{}, errors.New("photo download: invalid request")
	}
	req.Header.Set("Accept", "image/jpeg,image/png,image/webp,image/gif")
	req.Header.Set("User-Agent", "bitrix24-bridge/1")

	resp, err := f.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return FetchedPhoto{}, ctx.Err()
		}
		return FetchedPhoto{}, errors.New("photo download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return FetchedPhoto{}, fmt.Errorf("photo download: HTTP %d", resp.StatusCode)
	}

	rawCT := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if len(rawCT) > maxPhotoContentTypeLen {
		return FetchedPhoto{}, errors.New("photo download: invalid content type")
	}
	mediaType, _, err := mime.ParseMediaType(rawCT)
	if err != nil {
		return FetchedPhoto{}, errors.New("photo download: invalid content type")
	}
	mediaType = strings.ToLower(mediaType)
	if !strings.HasPrefix(mediaType, "image/") {
		return FetchedPhoto{}, errors.New("photo download: content type is not an image")
	}
	limit := f.MaxBytes
	if limit <= 0 {
		limit = defaultPhotoMaxBytes
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return FetchedPhoto{}, errors.New("photo download: read failed")
	}
	if len(data) == 0 {
		return FetchedPhoto{}, errors.New("photo download: empty file")
	}
	if int64(len(data)) > limit {
		return FetchedPhoto{}, fmt.Errorf("photo download: file is larger than %d bytes", limit)
	}
	ext, actualType, ok := detectImageType(data)
	if !ok {
		return FetchedPhoto{}, errors.New("photo download: unsupported image format")
	}
	switch mediaType {
	case "image/jpeg", "image/jpg", "image/png", "image/webp", "image/gif":
	default:
		return FetchedPhoto{}, errors.New("photo download: content type is not a supported image")
	}
	if !contentTypeMatches(mediaType, actualType) {
		return FetchedPhoto{}, errors.New("photo download: content type does not match image data")
	}
	return FetchedPhoto{Data: data, Ext: ext, ContentType: actualType}, nil
}

func contentTypeMatches(header, actual string) bool {
	if header == "image/jpg" {
		header = "image/jpeg"
	}
	return header == actual
}

func detectImageType(data []byte) (ext, mediaType string, ok bool) {
	switch {
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return ".jpg", "image/jpeg", true
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return ".png", "image/png", true
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return ".gif", "image/gif", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return ".webp", "image/webp", true
	default:
		return "", "", false
	}
}
