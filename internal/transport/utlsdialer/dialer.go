package utlsdialer

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/proxy"

	"tlsrequester/internal/dnsresolver"
	"tlsrequester/internal/fingerprint"
	"tlsrequester/pkg/requester"
)

var ErrALPNMismatch = errors.New("alpn mismatch")

type Options struct {
	DNS                requester.DNSConfig
	Profile            fingerprint.Profile
	Custom             *requester.TLSCustom
	Proxy              *url.URL
	ProxyResolve       string
	ServerName         string
	InsecureSkipVerify bool
	ConnectTimeout     time.Duration
	TLSTimeout         time.Duration
	ALPN               []string
	RequireALPN        string
}

type Dialer struct {
	opts     Options
	resolver *dnsresolver.Resolver
}

type TLSMeta struct {
	ALPN    string
	Profile string
}

type Conn struct {
	net.Conn
	meta TLSMeta
}

func (c *Conn) TLSMeta() TLSMeta {
	return c.meta
}

func New(opts Options) *Dialer {
	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = 10 * time.Second
	}
	if opts.TLSTimeout <= 0 {
		opts.TLSTimeout = 10 * time.Second
	}
	if len(opts.ALPN) == 0 {
		opts.ALPN = append([]string(nil), opts.Profile.ALPN...)
	}
	return &Dialer{
		opts:     opts,
		resolver: dnsresolver.New(opts.DNS),
	}
}

func (d *Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if d.opts.Proxy != nil {
		switch d.opts.Proxy.Scheme {
		case "socks5", "socks5h":
			return d.dialSOCKS(ctx, network, addr)
		case "http", "https":
			return nil, &requester.CodedError{
				Code:    "proxy_connect_failed",
				Message: "HTTP proxy for plain HTTP requests is not supported by the uTLS transport",
				Phase:   "proxy",
			}
		default:
			return nil, unsupportedProxy(d.opts.Proxy.Scheme)
		}
	}
	return d.dialDirect(ctx, network, addr)
}

func (d *Dialer) DialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	raw, err := d.dialBase(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		raw.Close()
		return nil, &requester.CodedError{Code: "invalid_request", Message: "invalid target address", Phase: "connect", Err: err}
	}
	serverName := d.opts.ServerName
	if serverName == "" {
		serverName = host
	}
	cfg := &utls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: d.opts.InsecureSkipVerify,
		NextProtos:         append([]string(nil), d.opts.ALPN...),
	}
	if err := fingerprint.ApplyCustom(cfg, d.opts.Custom); err != nil {
		raw.Close()
		return nil, &requester.CodedError{Code: "invalid_request", Message: "invalid tls_custom", Phase: "tls", Err: err}
	}
	uconn := utls.UClient(raw, cfg, d.opts.Profile.ClientID)
	trace := httptrace.ContextClientTrace(ctx)
	if trace != nil && trace.TLSHandshakeStart != nil {
		trace.TLSHandshakeStart()
	}
	err = d.handshake(ctx, uconn)
	state := uconn.ConnectionState()
	if trace != nil && trace.TLSHandshakeDone != nil {
		trace.TLSHandshakeDone(tls.ConnectionState{
			Version:                    state.Version,
			CipherSuite:                state.CipherSuite,
			NegotiatedProtocol:         state.NegotiatedProtocol,
			NegotiatedProtocolIsMutual: state.NegotiatedProtocolIsMutual,
			ServerName:                 serverName,
		}, err)
	}
	if err != nil {
		uconn.Close()
		return nil, &requester.CodedError{
			Code:      "tls_handshake_failed",
			Message:   "TLS handshake failed",
			Phase:     "tls",
			Retryable: true,
			Err:       err,
		}
	}
	if d.opts.RequireALPN != "" && state.NegotiatedProtocol != d.opts.RequireALPN {
		uconn.Close()
		return nil, fmt.Errorf("%w: negotiated %q, want %q", ErrALPNMismatch, state.NegotiatedProtocol, d.opts.RequireALPN)
	}
	return &Conn{
		Conn: uconn,
		meta: TLSMeta{
			ALPN:    state.NegotiatedProtocol,
			Profile: d.opts.Profile.Name,
		},
	}, nil
}

func (d *Dialer) handshake(ctx context.Context, conn *utls.UConn) error {
	if d.opts.TLSTimeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(d.opts.TLSTimeout))
		defer conn.SetDeadline(time.Time{})
	}
	done := make(chan error, 1)
	go func() {
		done <- conn.Handshake()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = conn.Close()
		return ctx.Err()
	}
}

func (d *Dialer) dialBase(ctx context.Context, network, targetAddr string) (net.Conn, error) {
	if d.opts.Proxy == nil {
		return d.dialDirect(ctx, network, targetAddr)
	}
	switch d.opts.Proxy.Scheme {
	case "http", "https":
		return d.dialHTTPConnect(ctx, network, targetAddr)
	case "socks5", "socks5h":
		return d.dialSOCKS(ctx, network, targetAddr)
	default:
		return nil, unsupportedProxy(d.opts.Proxy.Scheme)
	}
}

func (d *Dialer) dialDirect(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, &requester.CodedError{Code: "invalid_request", Message: "invalid address", Phase: "connect", Err: err}
	}
	var targets []string
	if ip := net.ParseIP(host); ip != nil {
		targets = []string{net.JoinHostPort(ip.String(), port)}
	} else {
		addrs, err := d.resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		targets = make([]string, 0, len(addrs))
		for _, addr := range addrs {
			targets = append(targets, net.JoinHostPort(addr.IP.String(), port))
		}
	}
	if len(targets) == 0 {
		return nil, &requester.CodedError{Code: "dns_failed", Message: "DNS lookup returned no addresses", Phase: "dns", Retryable: true}
	}
	var lastErr error
	for _, target := range targets {
		conn, err := d.dialTCP(ctx, network, target)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, &requester.CodedError{
		Code:      "tcp_connect_failed",
		Message:   "TCP connect failed",
		Phase:     "connect",
		Retryable: true,
		Err:       lastErr,
	}
}

func (d *Dialer) dialTCP(ctx context.Context, network, addr string) (net.Conn, error) {
	trace := httptrace.ContextClientTrace(ctx)
	if trace != nil && trace.ConnectStart != nil {
		trace.ConnectStart(network, addr)
	}
	dialer := net.Dialer{Timeout: d.opts.ConnectTimeout, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, network, addr)
	if trace != nil && trace.ConnectDone != nil {
		trace.ConnectDone(network, addr, err)
	}
	return conn, err
}

func (d *Dialer) dialHTTPConnect(ctx context.Context, network, targetAddr string) (net.Conn, error) {
	proxyAddr := canonicalAddr(d.opts.Proxy)
	conn, err := d.dialDirect(ctx, network, proxyAddr)
	if err != nil {
		return nil, &requester.CodedError{Code: "proxy_connect_failed", Message: "proxy TCP connect failed", Phase: "proxy", Retryable: true, Err: err}
	}
	if d.opts.Proxy.Scheme == "https" {
		host, _, splitErr := net.SplitHostPort(proxyAddr)
		if splitErr != nil {
			conn.Close()
			return nil, &requester.CodedError{Code: "proxy_connect_failed", Message: "invalid HTTPS proxy address", Phase: "proxy", Err: splitErr}
		}
		tlsConn := tls.Client(conn, &tls.Config{ServerName: host})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, &requester.CodedError{Code: "proxy_connect_failed", Message: "HTTPS proxy TLS handshake failed", Phase: "proxy", Retryable: true, Err: err}
		}
		conn = tlsConn
	}
	if d.opts.ConnectTimeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(d.opts.ConnectTimeout))
		defer conn.SetDeadline(time.Time{})
	}
	req := &http.Request{
		Method: "CONNECT",
		URL:    &url.URL{Opaque: targetAddr},
		Host:   targetAddr,
		Header: make(http.Header),
	}
	if auth := proxyAuth(d.opts.Proxy.User); auth != "" {
		req.Header.Set("Proxy-Authorization", auth)
	}
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, &requester.CodedError{Code: "proxy_connect_failed", Message: "proxy CONNECT write failed", Phase: "proxy", Retryable: true, Err: err}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		conn.Close()
		return nil, &requester.CodedError{Code: "proxy_connect_failed", Message: "proxy CONNECT read failed", Phase: "proxy", Retryable: true, Err: err}
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, &requester.CodedError{
			Code:    "proxy_connect_failed",
			Message: "proxy CONNECT failed",
			Phase:   "proxy",
			Err:     fmt.Errorf("proxy status %s", resp.Status),
		}
	}
	return conn, nil
}

func (d *Dialer) dialSOCKS(ctx context.Context, network, targetAddr string) (net.Conn, error) {
	proxyAddr := canonicalAddr(d.opts.Proxy)
	auth := socksAuth(d.opts.Proxy.User)
	forward := contextForwardDialer{ctx: ctx, dialer: d}
	socksDialer, err := proxy.SOCKS5(network, proxyAddr, auth, forward)
	if err != nil {
		return nil, &requester.CodedError{Code: "proxy_connect_failed", Message: "SOCKS5 dialer failed", Phase: "proxy", Err: err}
	}
	if d.opts.Proxy.Scheme == "socks5" && !strings.EqualFold(d.opts.ProxyResolve, "proxy") {
		resolved, err := d.localResolvedTarget(ctx, targetAddr)
		if err != nil {
			return nil, err
		}
		targetAddr = resolved
	}
	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conn, err := socksDialer.Dial(network, targetAddr)
		done <- result{conn: conn, err: err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			return nil, &requester.CodedError{Code: "proxy_connect_failed", Message: "SOCKS5 connect failed", Phase: "proxy", Retryable: true, Err: res.err}
		}
		return res.conn, nil
	case <-ctx.Done():
		return nil, &requester.CodedError{Code: "proxy_connect_failed", Message: "SOCKS5 connect canceled", Phase: "proxy", Retryable: true, Err: ctx.Err()}
	}
}

func (d *Dialer) localResolvedTarget(ctx context.Context, addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", &requester.CodedError{Code: "invalid_request", Message: "invalid target address", Phase: "connect", Err: err}
	}
	if ip := net.ParseIP(host); ip != nil {
		return net.JoinHostPort(ip.String(), port), nil
	}
	addrs, err := d.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return "", err
	}
	if len(addrs) == 0 {
		return "", &requester.CodedError{Code: "dns_failed", Message: "DNS lookup returned no addresses", Phase: "dns", Retryable: true}
	}
	return net.JoinHostPort(addrs[0].IP.String(), port), nil
}

type contextForwardDialer struct {
	ctx    context.Context
	dialer *Dialer
}

func (d contextForwardDialer) Dial(network, addr string) (net.Conn, error) {
	return d.dialer.dialDirect(d.ctx, network, addr)
}

func unsupportedProxy(scheme string) error {
	return &requester.CodedError{
		Code:    "proxy_connect_failed",
		Message: "unsupported proxy scheme",
		Phase:   "proxy",
		Err:     fmt.Errorf("scheme %q", scheme),
	}
}

func canonicalAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		default:
			port = "80"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func proxyAuth(user *url.Userinfo) string {
	if user == nil {
		return ""
	}
	username := user.Username()
	password, _ := user.Password()
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
}

func socksAuth(user *url.Userinfo) *proxy.Auth {
	if user == nil {
		return nil
	}
	password, _ := user.Password()
	return &proxy.Auth{
		User:     user.Username(),
		Password: password,
	}
}
