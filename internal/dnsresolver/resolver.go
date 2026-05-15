package dnsresolver

import (
	"context"
	"net"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"tlsrequester/pkg/requester"
)

type Resolver struct {
	servers []string
	timeout time.Duration
	next    atomic.Uint64
}

func New(cfg requester.DNSConfig) *Resolver {
	timeout := time.Duration(cfg.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	servers := make([]string, 0, len(cfg.Servers))
	for _, server := range cfg.Servers {
		server = normalizeServer(server)
		if server != "" {
			servers = append(servers, server)
		}
	}
	return &Resolver{servers: servers, timeout: timeout}
}

func (r *Resolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	trace := httptrace.ContextClientTrace(ctx)
	if trace != nil && trace.DNSStart != nil {
		trace.DNSStart(httptrace.DNSStartInfo{Host: host})
	}
	resolver := net.DefaultResolver
	if len(r.servers) > 0 {
		server := r.servers[int(r.next.Add(1)-1)%len(r.servers)]
		resolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialer := net.Dialer{Timeout: r.timeout}
				return dialer.DialContext(ctx, network, server)
			},
		}
	}
	lookupCtx := ctx
	var cancel context.CancelFunc
	if r.timeout > 0 {
		lookupCtx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}
	addrs, err := resolver.LookupIPAddr(lookupCtx, host)
	if trace != nil && trace.DNSDone != nil {
		trace.DNSDone(httptrace.DNSDoneInfo{Addrs: addrs, Err: err})
	}
	if err != nil {
		return nil, &requester.CodedError{
			Code:      "dns_failed",
			Message:   "DNS lookup failed",
			Phase:     "dns",
			Retryable: true,
			Err:       err,
		}
	}
	return addrs, nil
}

func normalizeServer(server string) string {
	server = strings.TrimSpace(server)
	if server == "" {
		return ""
	}
	if strings.Contains(server, "://") {
		if strings.HasPrefix(server, "udp://") {
			server = strings.TrimPrefix(server, "udp://")
		} else if strings.HasPrefix(server, "tcp://") {
			server = strings.TrimPrefix(server, "tcp://")
		}
	}
	if _, _, err := net.SplitHostPort(server); err == nil {
		return server
	}
	return net.JoinHostPort(server, "53")
}
