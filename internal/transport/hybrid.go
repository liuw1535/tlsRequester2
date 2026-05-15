package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http2"

	"tlsrequester/internal/fingerprint"
	"tlsrequester/internal/transport/utlsdialer"
	"tlsrequester/pkg/requester"
)

type HybridTransport struct {
	h1 *http.Transport
	h2 interface {
		http.RoundTripper
		CloseIdleConnections()
	}
	h2Enabled bool
}

type Options struct {
	Config             requester.ClientConfig
	Request            requester.Request
	Timeouts           requester.Timeouts
	Profile            fingerprint.Profile
	Proxy              *url.URL
	InsecureSkipVerify bool
}

func NewHybrid(opts Options) *HybridTransport {
	pool := opts.Config.Pool
	dnsCfg := opts.Config.DNS
	if opts.Request.DNS != nil {
		dnsCfg = *opts.Request.DNS
	}
	proxyResolve := ""
	if opts.Request.Proxy != nil {
		proxyResolve = opts.Request.Proxy.Resolve
	}
	base := utlsdialer.Options{
		DNS:                dnsCfg,
		Profile:            opts.Profile,
		Custom:             opts.Request.TLSCustom,
		Proxy:              opts.Proxy,
		ProxyResolve:       proxyResolve,
		ServerName:         opts.Request.SNI,
		InsecureSkipVerify: opts.InsecureSkipVerify,
		ConnectTimeout:     opts.Timeouts.ConnectTimeout(),
		TLSTimeout:         opts.Timeouts.TLSTimeout(),
	}
	h1Dialer := utlsdialer.New(withALPN(base, []string{"http/1.1"}, ""))
	h2Dialer := utlsdialer.New(withALPN(base, opts.Profile.ALPN, "h2"))
	h1 := &http.Transport{
		DialContext:           h1Dialer.DialContext,
		DialTLSContext:        h1Dialer.DialTLSContext,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		DisableCompression:    !opts.Request.AutoDecompress,
		DisableKeepAlives:     pool.DisableKeepAlive,
		MaxIdleConns:          pool.MaxIdleConns,
		MaxIdleConnsPerHost:   pool.MaxIdleConnsPerHost,
		MaxConnsPerHost:       pool.MaxConnsPerHost,
		IdleConnTimeout:       time.Duration(pool.IdleConnTimeoutMS) * time.Millisecond,
		ResponseHeaderTimeout: opts.Timeouts.ResponseHeaderTimeout(),
	}
	var h2 interface {
		http.RoundTripper
		CloseIdleConnections()
	}
	if useBrowserH2(opts.Request, opts.Profile) {
		h2 = newBrowserH2Transport(h2Dialer, opts.Request.AutoDecompress)
	} else {
		h2 = &http2.Transport{
			DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
				return h2Dialer.DialTLSContext(ctx, network, addr)
			},
			DisableCompression: !opts.Request.AutoDecompress,
			ReadIdleTimeout:    30 * time.Second,
			PingTimeout:        15 * time.Second,
		}
	}
	return &HybridTransport{
		h1:        h1,
		h2:        h2,
		h2Enabled: opts.Profile.SupportsH2 && !opts.Request.DisableHTTP2,
	}
}

func (t *HybridTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.h2Enabled && req.URL.Scheme == "https" {
		resp, err := t.h2.RoundTrip(req)
		if err == nil {
			return resp, nil
		}
		if !errors.Is(err, utlsdialer.ErrALPNMismatch) {
			return nil, err
		}
	}
	return t.h1.RoundTrip(req)
}

func (t *HybridTransport) CloseIdleConnections() {
	t.h1.CloseIdleConnections()
	t.h2.CloseIdleConnections()
}

func withALPN(opts utlsdialer.Options, alpn []string, require string) utlsdialer.Options {
	opts.ALPN = append([]string(nil), alpn...)
	opts.RequireALPN = require
	return opts
}

func useBrowserH2(req requester.Request, profile fingerprint.Profile) bool {
	n := normalizeProfileName(req.HTTP2Profile)
	if n == "golang" || n == "go" || n == "default" {
		return false
	}
	if n == "chrome" || n == "chrome_120" || n == "chrome_124" || n == "edge" {
		return true
	}
	if n != "" {
		return false
	}
	switch profile.Name {
	case "chrome", "edge":
		return true
	default:
		return false
	}
}

func normalizeProfileName(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	name = strings.ReplaceAll(name, "-", "_")
	return name
}

func CacheKey(cfg requester.ClientConfig, req requester.Request, timeouts requester.Timeouts, profile fingerprint.Profile, proxyURL *url.URL, insecure bool) string {
	var b strings.Builder
	write := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte('|')
	}
	write(profile.Name)
	write(req.SNI)
	write(strconv.FormatBool(req.DisableHTTP2))
	write(normalizeProfileName(req.HTTP2Profile))
	write(normalizeProfileName(req.HeaderOrderProfile))
	write(strconv.FormatBool(req.AutoDecompress))
	write(strconv.FormatBool(insecure))
	if proxyURL != nil {
		write(proxyURL.String())
	}
	dnsCfg := cfg.DNS
	if req.DNS != nil {
		dnsCfg = *req.DNS
	}
	write(strings.Join(dnsCfg.Servers, ","))
	write(strconv.Itoa(dnsCfg.TimeoutMS))
	write(strconv.Itoa(timeouts.ConnectTimeoutMS))
	write(strconv.Itoa(timeouts.TLSTimeoutMS))
	write(strconv.Itoa(timeouts.ResponseHeaderTimeoutMS))
	write(strconv.Itoa(cfg.Pool.MaxIdleConns))
	write(strconv.Itoa(cfg.Pool.MaxIdleConnsPerHost))
	write(strconv.Itoa(cfg.Pool.MaxConnsPerHost))
	write(strconv.Itoa(cfg.Pool.IdleConnTimeoutMS))
	write(strconv.FormatBool(cfg.Pool.DisableKeepAlive))
	if req.TLSCustom != nil {
		write(strings.Join(req.TLSCustom.ALPN, ","))
		write(req.TLSCustom.MinVersion)
		write(req.TLSCustom.MaxVersion)
		write(strings.Join(req.TLSCustom.CipherSuites, ","))
		write(strings.Join(req.TLSCustom.Curves, ","))
	}
	return b.String()
}
