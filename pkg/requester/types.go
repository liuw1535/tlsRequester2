package requester

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	DefaultMaxBufferBytes = 4 << 20
	DefaultReadChunkBytes = 32 << 10
)

type ServerConfig struct {
	Listen    string       `json:"listen"`
	AuthToken string       `json:"auth_token,omitempty"`
	Client    ClientConfig `json:"client"`
}

type ClientConfig struct {
	DNS                DNSConfig  `json:"dns"`
	DefaultTimeouts    Timeouts   `json:"timeouts"`
	Pool               PoolConfig `json:"pool"`
	MaxConcurrency     int        `json:"max_concurrency"`
	InsecureSkipVerify bool       `json:"insecure_skip_verify"`
	DefaultTLSProfile  string     `json:"default_tls_profile"`
}

type DNSConfig struct {
	Servers   []string `json:"servers"`
	TimeoutMS int      `json:"timeout_ms"`
}

type PoolConfig struct {
	MaxIdleConns        int  `json:"max_idle_conns"`
	MaxIdleConnsPerHost int  `json:"max_idle_conns_per_host"`
	MaxConnsPerHost     int  `json:"max_conns_per_host"`
	IdleConnTimeoutMS   int  `json:"idle_conn_timeout_ms"`
	DisableKeepAlive    bool `json:"disable_keepalive"`
}

type Timeouts struct {
	ConnectTimeoutMS        int `json:"connect_timeout_ms"`
	TLSTimeoutMS            int `json:"tls_timeout_ms"`
	ResponseHeaderTimeoutMS int `json:"response_header_timeout_ms"`
	StreamIdleTimeoutMS     int `json:"stream_idle_timeout_ms"`
	TotalTimeoutMS          int `json:"total_timeout_ms"`
}

type Request struct {
	RequestID               string       `json:"request_id,omitempty"`
	Method                  string       `json:"method"`
	URL                     string       `json:"url"`
	Headers                 HeaderMap    `json:"headers,omitempty"`
	BodyEncoding            string       `json:"body_encoding,omitempty"`
	Body                    string       `json:"body,omitempty"`
	TLSProfile              string       `json:"tls_profile,omitempty"`
	HTTP2Profile            string       `json:"http2_profile,omitempty"`
	HeaderOrderProfile      string       `json:"header_order_profile,omitempty"`
	RandomizeExtensionOrder bool         `json:"randomize_extension_order,omitempty"`
	TLSCustom               *TLSCustom   `json:"tls_custom,omitempty"`
	Proxy                   *ProxyConfig `json:"proxy,omitempty"`
	DNS                     *DNSConfig   `json:"dns,omitempty"`
	SNI                     string       `json:"sni,omitempty"`
	TimeoutMS               int          `json:"timeout_ms,omitempty"`
	Timeouts                Timeouts     `json:"timeouts,omitempty"`
	Stream                  bool         `json:"stream,omitempty"`
	MaxBufferBytes          int64        `json:"max_buffer_bytes,omitempty"`
	ReadChunkBytes          int          `json:"read_chunk_bytes,omitempty"`
	AutoDecompress          bool         `json:"auto_decompress,omitempty"`
	InsecureSkipVerify      *bool        `json:"insecure_skip_verify,omitempty"`
	DisableHTTP2            bool         `json:"disable_http2,omitempty"`
}

type TLSCustom struct {
	MinVersion          string   `json:"min_version,omitempty"`
	MaxVersion          string   `json:"max_version,omitempty"`
	CipherSuites        []string `json:"cipher_suites,omitempty"`
	Curves              []string `json:"curves,omitempty"`
	ALPN                []string `json:"alpn,omitempty"`
	SignatureAlgorithms []string `json:"signature_algorithms,omitempty"`
}

type ProxyConfig struct {
	URL              string `json:"url"`
	ConnectTimeoutMS int    `json:"connect_timeout_ms,omitempty"`
	Resolve          string `json:"resolve,omitempty"`
}

func (p *ProxyConfig) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		p.URL = s
		return nil
	}
	type proxyConfig ProxyConfig
	var cfg proxyConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	*p = ProxyConfig(cfg)
	return nil
}

func (p ProxyConfig) MarshalJSON() ([]byte, error) {
	if p.ConnectTimeoutMS == 0 && p.Resolve == "" {
		return json.Marshal(p.URL)
	}
	type proxyConfig ProxyConfig
	return json.Marshal(proxyConfig(p))
}

type HeaderMap http.Header

func (h *HeaderMap) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		*h = HeaderMap{}
		return nil
	}
	var multi map[string][]string
	if err := json.Unmarshal(data, &multi); err == nil {
		out := make(http.Header, len(multi))
		for k, vals := range multi {
			for _, v := range vals {
				out.Add(k, v)
			}
		}
		*h = HeaderMap(out)
		return nil
	}
	var single map[string]string
	if err := json.Unmarshal(data, &single); err != nil {
		return err
	}
	out := make(http.Header, len(single))
	for k, v := range single {
		out.Set(k, v)
	}
	*h = HeaderMap(out)
	return nil
}

func (h HeaderMap) MarshalJSON() ([]byte, error) {
	return json.Marshal(http.Header(h))
}

func (h HeaderMap) HTTPHeader() http.Header {
	out := make(http.Header, len(h))
	for k, vals := range h {
		copied := make([]string, len(vals))
		copy(copied, vals)
		out[k] = copied
	}
	return out
}

type Response struct {
	RequestID    string    `json:"request_id"`
	Status       int       `json:"status"`
	Headers      HeaderMap `json:"headers"`
	BodyEncoding string    `json:"body_encoding"`
	Body         string    `json:"body"`
	TLS          TLSInfo   `json:"tls"`
	Timings      Timings   `json:"timings"`
}

type TLSInfo struct {
	ALPN    string `json:"alpn"`
	Profile string `json:"profile"`
	Reused  bool   `json:"reused"`
}

type Timings struct {
	DNSMS     int64 `json:"dns_ms,omitempty"`
	ConnectMS int64 `json:"connect_ms,omitempty"`
	TLSMS     int64 `json:"tls_ms,omitempty"`
	TTFBMS    int64 `json:"ttfb_ms,omitempty"`
	TotalMS   int64 `json:"total_ms,omitempty"`
}

type StreamFrame struct {
	Type      string    `json:"type"`
	Status    int       `json:"status,omitempty"`
	Headers   HeaderMap `json:"headers,omitempty"`
	Encoding  string    `json:"encoding,omitempty"`
	Data      string    `json:"data,omitempty"`
	Trailers  HeaderMap `json:"trailers,omitempty"`
	Error     *Error    `json:"error,omitempty"`
	TLS       *TLSInfo  `json:"tls,omitempty"`
	Timings   *Timings  `json:"timings,omitempty"`
	BytesRead int64     `json:"bytes_read,omitempty"`
	RequestID string    `json:"request_id,omitempty"`
}

type Error struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Detail    string `json:"detail,omitempty"`
	Retryable bool   `json:"retryable"`
	Phase     string `json:"phase,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

type ErrorResponse struct {
	Error Error `json:"error"`
}

type CodedError struct {
	Code      string
	Message   string
	Phase     string
	Retryable bool
	Err       error
}

func (e *CodedError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err == nil {
		return e.Message
	}
	if e.Message == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("%s: %v", e.Message, e.Err)
}

func (e *CodedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func DefaultServerConfig() ServerConfig {
	return ServerConfig{
		Listen: "127.0.0.1:9443",
		Client: DefaultClientConfig(),
	}
}

func DefaultClientConfig() ClientConfig {
	return ClientConfig{
		DNS: DNSConfig{
			TimeoutMS: 5000,
		},
		DefaultTimeouts: Timeouts{
			ConnectTimeoutMS:        10000,
			TLSTimeoutMS:            10000,
			ResponseHeaderTimeoutMS: 30000,
			StreamIdleTimeoutMS:     60000,
		},
		Pool: PoolConfig{
			MaxIdleConns:        1024,
			MaxIdleConnsPerHost: 64,
			MaxConnsPerHost:     256,
			IdleConnTimeoutMS:   90000,
		},
		MaxConcurrency:    1024,
		DefaultTLSProfile: "chrome",
	}
}

func (c *ServerConfig) ApplyDefaults() {
	def := DefaultServerConfig()
	if c.Listen == "" {
		c.Listen = def.Listen
	}
	c.Client.ApplyDefaults()
}

func (c *ClientConfig) ApplyDefaults() {
	def := DefaultClientConfig()
	if c.DNS.TimeoutMS == 0 {
		c.DNS.TimeoutMS = def.DNS.TimeoutMS
	}
	if c.DefaultTimeouts.ConnectTimeoutMS == 0 {
		c.DefaultTimeouts.ConnectTimeoutMS = def.DefaultTimeouts.ConnectTimeoutMS
	}
	if c.DefaultTimeouts.TLSTimeoutMS == 0 {
		c.DefaultTimeouts.TLSTimeoutMS = def.DefaultTimeouts.TLSTimeoutMS
	}
	if c.DefaultTimeouts.ResponseHeaderTimeoutMS == 0 {
		c.DefaultTimeouts.ResponseHeaderTimeoutMS = def.DefaultTimeouts.ResponseHeaderTimeoutMS
	}
	if c.DefaultTimeouts.StreamIdleTimeoutMS == 0 {
		c.DefaultTimeouts.StreamIdleTimeoutMS = def.DefaultTimeouts.StreamIdleTimeoutMS
	}
	if c.Pool.MaxIdleConns == 0 {
		c.Pool.MaxIdleConns = def.Pool.MaxIdleConns
	}
	if c.Pool.MaxIdleConnsPerHost == 0 {
		c.Pool.MaxIdleConnsPerHost = def.Pool.MaxIdleConnsPerHost
	}
	if c.Pool.MaxConnsPerHost == 0 {
		c.Pool.MaxConnsPerHost = def.Pool.MaxConnsPerHost
	}
	if c.Pool.IdleConnTimeoutMS == 0 {
		c.Pool.IdleConnTimeoutMS = def.Pool.IdleConnTimeoutMS
	}
	if c.MaxConcurrency == 0 {
		c.MaxConcurrency = def.MaxConcurrency
	}
	if c.DefaultTLSProfile == "" {
		c.DefaultTLSProfile = def.DefaultTLSProfile
	}
}

func (r Request) EffectiveTimeouts(base Timeouts) Timeouts {
	out := base
	merge := func(v int, dst *int) {
		if v > 0 {
			*dst = v
		}
	}
	merge(r.Timeouts.ConnectTimeoutMS, &out.ConnectTimeoutMS)
	merge(r.Timeouts.TLSTimeoutMS, &out.TLSTimeoutMS)
	merge(r.Timeouts.ResponseHeaderTimeoutMS, &out.ResponseHeaderTimeoutMS)
	merge(r.Timeouts.StreamIdleTimeoutMS, &out.StreamIdleTimeoutMS)
	merge(r.Timeouts.TotalTimeoutMS, &out.TotalTimeoutMS)
	if r.TimeoutMS > 0 {
		out.TotalTimeoutMS = r.TimeoutMS
		if r.Timeouts.ResponseHeaderTimeoutMS == 0 {
			out.ResponseHeaderTimeoutMS = r.TimeoutMS
		}
	}
	return out
}

func (r Request) EffectiveMaxBufferBytes() int64 {
	if r.MaxBufferBytes > 0 {
		return r.MaxBufferBytes
	}
	return DefaultMaxBufferBytes
}

func (r Request) EffectiveReadChunkBytes() int {
	if r.ReadChunkBytes > 0 {
		return r.ReadChunkBytes
	}
	return DefaultReadChunkBytes
}

func (r Request) EffectiveTLSProfile(defaultProfile string) string {
	if r.TLSProfile != "" {
		return strings.ToLower(r.TLSProfile)
	}
	if defaultProfile != "" {
		return strings.ToLower(defaultProfile)
	}
	return "chrome"
}

func (t Timeouts) ConnectTimeout() time.Duration {
	return time.Duration(t.ConnectTimeoutMS) * time.Millisecond
}

func (t Timeouts) TLSTimeout() time.Duration {
	return time.Duration(t.TLSTimeoutMS) * time.Millisecond
}

func (t Timeouts) ResponseHeaderTimeout() time.Duration {
	return time.Duration(t.ResponseHeaderTimeoutMS) * time.Millisecond
}

func (t Timeouts) StreamIdleTimeout() time.Duration {
	return time.Duration(t.StreamIdleTimeoutMS) * time.Millisecond
}

func (t Timeouts) TotalTimeout() time.Duration {
	return time.Duration(t.TotalTimeoutMS) * time.Millisecond
}
