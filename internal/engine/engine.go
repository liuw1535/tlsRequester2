package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tlsrequester/internal/fingerprint"
	"tlsrequester/internal/stream"
	"tlsrequester/internal/transport"
	"tlsrequester/pkg/requester"
)

type Engine struct {
	cfg        requester.ClientConfig
	sem        chan struct{}
	mu         sync.Mutex
	clients    map[string]*http.Client
	transports map[string]*transport.HybridTransport
	seq        atomic.Uint64
}

const defaultBrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

func New(cfg requester.ClientConfig) *Engine {
	cfg.ApplyDefaults()
	maxConcurrency := cfg.MaxConcurrency
	if maxConcurrency <= 0 {
		maxConcurrency = 1024
	}
	return &Engine{
		cfg:        cfg,
		sem:        make(chan struct{}, maxConcurrency),
		clients:    make(map[string]*http.Client),
		transports: make(map[string]*transport.HybridTransport),
	}
}

func (e *Engine) Do(ctx context.Context, req requester.Request) (*requester.Response, error) {
	req.Stream = false
	if err := e.acquire(ctx); err != nil {
		return nil, err
	}
	defer e.release()
	req = e.prepareRequest(req)
	start := time.Now()
	timeouts := req.EffectiveTimeouts(e.cfg.DefaultTimeouts)
	if d := timeouts.TotalTimeout(); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	resp, meta, err := e.doHeaders(ctx, req, timeouts, start)
	if err != nil {
		return nil, e.toError(err, req.RequestID)
	}
	defer resp.Body.Close()
	defer meta.cancel()
	limit := req.EffectiveMaxBufferBytes()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, e.toError(&requester.CodedError{
			Code:      "response_body_failed",
			Message:   "response body read failed",
			Phase:     "response_body",
			Retryable: true,
			Err:       err,
		}, req.RequestID)
	}
	if int64(len(data)) > limit {
		return nil, e.toError(&requester.CodedError{
			Code:    "buffer_limit_exceeded",
			Message: "response body exceeded max_buffer_bytes",
			Phase:   "response_body",
			Err:     fmt.Errorf("limit %d bytes", limit),
		}, req.RequestID)
	}
	timings := meta.timings.snapshot(start)
	timings.TotalMS = elapsedMS(start)
	return &requester.Response{
		RequestID:    req.RequestID,
		Status:       resp.StatusCode,
		Headers:      requester.HeaderMap(resp.Header.Clone()),
		BodyEncoding: "base64",
		Body:         base64.StdEncoding.EncodeToString(data),
		TLS: requester.TLSInfo{
			ALPN:    protocolALPN(resp),
			Profile: meta.profile,
			Reused:  meta.reused,
		},
		Timings: timings,
	}, nil
}

func (e *Engine) Stream(ctx context.Context, req requester.Request) <-chan requester.StreamFrame {
	out := make(chan requester.StreamFrame, 8)
	go func() {
		defer close(out)
		if err := e.acquire(ctx); err != nil {
			e.sendFrame(ctx, out, requester.StreamFrame{Type: "error", Error: e.toWireError(err, req.RequestID)})
			return
		}
		defer e.release()
		req.Stream = true
		req = e.prepareRequest(req)
		start := time.Now()
		timeouts := req.EffectiveTimeouts(e.cfg.DefaultTimeouts)
		if d := timeouts.TotalTimeout(); d > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, d)
			defer cancel()
		}
		resp, meta, err := e.doHeaders(ctx, req, timeouts, start)
		if err != nil {
			e.sendFrame(ctx, out, requester.StreamFrame{
				Type:      "error",
				RequestID: req.RequestID,
				Error:     e.toWireError(err, req.RequestID),
			})
			return
		}
		defer resp.Body.Close()
		defer meta.cancel()
		headers := requester.StreamFrame{
			Type:      "headers",
			RequestID: req.RequestID,
			Status:    resp.StatusCode,
			Headers:   requester.HeaderMap(resp.Header.Clone()),
			TLS: &requester.TLSInfo{
				ALPN:    protocolALPN(resp),
				Profile: meta.profile,
				Reused:  meta.reused,
			},
		}
		if !e.sendFrame(ctx, out, headers) {
			return
		}
		chunkSize := req.EffectiveReadChunkBytes()
		var bytesRead int64
		readErr := error(nil)
		bytesRead, readErr = stream.ReadChunks(ctx, resp.Body, chunkSize, timeouts.StreamIdleTimeout(), func(chunk []byte) error {
			frame := requester.StreamFrame{
				Type:      "data",
				RequestID: req.RequestID,
				Encoding:  "base64",
				Data:      base64.StdEncoding.EncodeToString(chunk),
			}
			if !e.sendFrame(ctx, out, frame) {
				return ctx.Err()
			}
			return nil
		})
		if readErr != nil {
			code := "response_body_failed"
			message := "response body read failed"
			if errors.Is(readErr, stream.ErrIdleTimeout) {
				code = "stream_idle_timeout"
				message = "stream idle timeout"
			}
			e.sendFrame(ctx, out, requester.StreamFrame{
				Type:      "error",
				RequestID: req.RequestID,
				BytesRead: bytesRead,
				Error: e.toWireError(&requester.CodedError{
					Code:      code,
					Message:   message,
					Phase:     "response_body",
					Retryable: true,
					Err:       readErr,
				}, req.RequestID),
			})
			return
		}
		if len(resp.Trailer) > 0 {
			if !e.sendFrame(ctx, out, requester.StreamFrame{
				Type:      "trailers",
				RequestID: req.RequestID,
				Trailers:  requester.HeaderMap(resp.Trailer.Clone()),
			}) {
				return
			}
		}
		timings := meta.timings.snapshot(start)
		timings.TotalMS = elapsedMS(start)
		e.sendFrame(ctx, out, requester.StreamFrame{
			Type:      "end",
			RequestID: req.RequestID,
			BytesRead: bytesRead,
			Timings:   &timings,
		})
	}()
	return out
}

func (e *Engine) CloseIdleConnections() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, tr := range e.transports {
		tr.CloseIdleConnections()
	}
}

type requestMeta struct {
	requestID string
	profile   string
	reused    bool
	timings   *traceTimings
	cancel    context.CancelFunc
}

func (e *Engine) doHeaders(ctx context.Context, req requester.Request, timeouts requester.Timeouts, start time.Time) (*http.Response, *requestMeta, error) {
	body, getBody, err := requestBody(req)
	if err != nil {
		return nil, nil, err
	}
	httpReq, err := http.NewRequest(req.Method, req.URL, body)
	if err != nil {
		return nil, nil, &requester.CodedError{Code: "invalid_request", Message: "invalid request", Phase: "request", Err: err}
	}
	httpReq.GetBody = getBody
	httpReq.Header = req.Headers.HTTPHeader()
	if host := firstHeader(httpReq.Header, "Host"); host != "" {
		httpReq.Host = host
		httpReq.Header.Del("Host")
	}
	client, profile, err := e.clientFor(req, timeouts)
	if err != nil {
		return nil, nil, err
	}
	traceState := &traceTimings{}
	reqCtx, cancel := context.WithCancel(ctx)
	trace := traceState.clientTrace(start)
	httpReq = httpReq.WithContext(httptrace.WithClientTrace(reqCtx, trace))
	resCh := make(chan struct {
		resp *http.Response
		err  error
	}, 1)
	go func() {
		resp, err := client.Do(httpReq)
		resCh <- struct {
			resp *http.Response
			err  error
		}{resp: resp, err: err}
	}()
	var timer *time.Timer
	var timerC <-chan time.Time
	if d := timeouts.ResponseHeaderTimeout(); d > 0 {
		timer = time.NewTimer(d)
		timerC = timer.C
		defer timer.Stop()
	}
	var resp *http.Response
	select {
	case result := <-resCh:
		if result.err != nil {
			cancel()
			return nil, nil, mapRoundTripError(result.err)
		}
		resp = result.resp
	case <-timerC:
		cancel()
		return nil, nil, &requester.CodedError{
			Code:      "timeout",
			Message:   "response header timeout",
			Phase:     "response_header",
			Retryable: true,
			Err:       context.DeadlineExceeded,
		}
	case <-ctx.Done():
		cancel()
		return nil, nil, mapContextError(ctx.Err())
	}
	if traceState.ttfbMS.Load() == 0 {
		traceState.ttfbMS.Store(elapsedMS(start))
	}
	meta := &requestMeta{
		requestID: req.RequestID,
		profile:   profile.Name,
		reused:    traceState.reused.Load(),
		timings:   traceState,
		cancel:    cancel,
	}
	return resp, meta, nil
}

func (e *Engine) clientFor(req requester.Request, timeouts requester.Timeouts) (*http.Client, fingerprint.Profile, error) {
	profile, err := fingerprint.Lookup(req.EffectiveTLSProfile(e.cfg.DefaultTLSProfile), req.RandomizeExtensionOrder)
	if err != nil {
		return nil, profile, &requester.CodedError{Code: "invalid_request", Message: "invalid TLS profile", Phase: "tls", Err: err}
	}
	proxyURL, err := parseProxy(req.Proxy)
	if err != nil {
		return nil, profile, err
	}
	insecure := e.cfg.InsecureSkipVerify
	if req.InsecureSkipVerify != nil {
		insecure = *req.InsecureSkipVerify
	}
	key := transport.CacheKey(e.cfg, req, timeouts, profile, proxyURL, insecure)
	e.mu.Lock()
	defer e.mu.Unlock()
	if client := e.clients[key]; client != nil {
		return client, profile, nil
	}
	tr := transport.NewHybrid(transport.Options{
		Config:             e.cfg,
		Request:            req,
		Timeouts:           timeouts,
		Profile:            profile,
		Proxy:              proxyURL,
		InsecureSkipVerify: insecure,
	})
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return &requester.CodedError{Code: "too_many_redirects", Message: "too many redirects", Phase: "response_header"}
			}
			return nil
		},
	}
	e.clients[key] = client
	e.transports[key] = tr
	return client, profile, nil
}

func (e *Engine) prepareRequest(req requester.Request) requester.Request {
	if req.RequestID == "" {
		req.RequestID = e.nextRequestID()
	}
	if req.Method == "" {
		req.Method = http.MethodGet
	}
	req.Method = strings.ToUpper(req.Method)
	e.applyBrowserHeaderDefaults(&req)
	return req
}

func (e *Engine) applyBrowserHeaderDefaults(req *requester.Request) {
	if !isBrowserProfile(req.EffectiveTLSProfile(e.cfg.DefaultTLSProfile)) {
		return
	}
	if req.Headers == nil {
		req.Headers = requester.HeaderMap{}
	}
	h := http.Header(req.Headers)
	if firstHeader(h, "User-Agent") == "" {
		h.Set("User-Agent", defaultBrowserUA)
	}
	if firstHeader(h, "Accept") == "" {
		h.Set("Accept", "*/*")
	}
	if firstHeader(h, "Accept-Language") == "" {
		h.Set("Accept-Language", "en-US,en;q=0.9")
	}
	req.Headers = requester.HeaderMap(h)
}

func isBrowserProfile(name string) bool {
	switch strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "-", "_") {
	case "chrome", "chrome_120", "chrome_120+", "chrome_124", "edge":
		return true
	default:
		return false
	}
}

func (e *Engine) nextRequestID() string {
	n := e.seq.Add(1)
	return fmt.Sprintf("req_%x_%x", time.Now().UnixNano(), n)
}

func (e *Engine) acquire(ctx context.Context) error {
	select {
	case e.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return mapContextError(ctx.Err())
	}
}

func (e *Engine) release() {
	<-e.sem
}

func (e *Engine) sendFrame(ctx context.Context, out chan<- requester.StreamFrame, frame requester.StreamFrame) bool {
	select {
	case out <- frame:
		return true
	case <-ctx.Done():
		return false
	}
}

func requestBody(req requester.Request) (io.ReadCloser, func() (io.ReadCloser, error), error) {
	if req.Body == "" {
		return nil, nil, nil
	}
	switch strings.ToLower(req.BodyEncoding) {
	case "", "base64":
		data, err := base64.StdEncoding.DecodeString(req.Body)
		if err != nil {
			return nil, nil, &requester.CodedError{Code: "invalid_request", Message: "invalid base64 body", Phase: "request_body", Err: err}
		}
		makeBody := func() io.ReadCloser {
			return io.NopCloser(bytes.NewReader(data))
		}
		return makeBody(), func() (io.ReadCloser, error) { return makeBody(), nil }, nil
	case "text", "utf-8", "utf8", "raw":
		data := []byte(req.Body)
		makeBody := func() io.ReadCloser {
			return io.NopCloser(bytes.NewReader(data))
		}
		return makeBody(), func() (io.ReadCloser, error) { return makeBody(), nil }, nil
	default:
		return nil, nil, &requester.CodedError{Code: "invalid_request", Message: "unsupported body_encoding", Phase: "request_body", Err: fmt.Errorf("%q", req.BodyEncoding)}
	}
}

func parseProxy(proxyCfg *requester.ProxyConfig) (*url.URL, error) {
	if proxyCfg == nil || proxyCfg.URL == "" {
		return nil, nil
	}
	u, err := url.Parse(proxyCfg.URL)
	if err != nil {
		return nil, &requester.CodedError{Code: "invalid_request", Message: "invalid proxy URL", Phase: "proxy", Err: err}
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, &requester.CodedError{Code: "invalid_request", Message: "invalid proxy URL", Phase: "proxy", Err: fmt.Errorf("proxy URL must include scheme and host")}
	}
	return u, nil
}

func firstHeader(h http.Header, key string) string {
	for k, vals := range h {
		if strings.EqualFold(k, key) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func protocolALPN(resp *http.Response) string {
	if resp == nil {
		return ""
	}
	if resp.TLS != nil && resp.TLS.NegotiatedProtocol != "" {
		return resp.TLS.NegotiatedProtocol
	}
	if resp.ProtoMajor == 2 {
		return "h2"
	}
	if resp.ProtoMajor == 1 {
		return "http/1.1"
	}
	return resp.Proto
}

func mapRoundTripError(err error) error {
	var coded *requester.CodedError
	if errors.As(err, &coded) {
		return coded
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return mapContextError(err)
	}
	return &requester.CodedError{
		Code:      "internal_error",
		Message:   "request failed",
		Phase:     "transport",
		Retryable: true,
		Err:       err,
	}
}

func mapContextError(err error) error {
	if errors.Is(err, context.Canceled) {
		return &requester.CodedError{Code: "canceled", Message: "request canceled", Phase: "request", Err: err}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &requester.CodedError{Code: "timeout", Message: "request timeout", Phase: "request", Retryable: true, Err: err}
	}
	return err
}

func (e *Engine) toError(err error, requestID string) error {
	if err == nil {
		return nil
	}
	wire := e.toWireError(err, requestID)
	return &requester.CodedError{
		Code:      wire.Code,
		Message:   wire.Message,
		Phase:     wire.Phase,
		Retryable: wire.Retryable,
		Err:       err,
	}
}

func (e *Engine) toWireError(err error, requestID string) *requester.Error {
	if err == nil {
		return nil
	}
	var coded *requester.CodedError
	if errors.As(err, &coded) {
		msg := coded.Message
		if msg == "" {
			msg = coded.Code
		}
		return &requester.Error{
			Code:      coded.Code,
			Message:   msg,
			Detail:    detail(err, coded.Err),
			Retryable: coded.Retryable,
			Phase:     coded.Phase,
			RequestID: requestID,
		}
	}
	return &requester.Error{
		Code:      "internal_error",
		Message:   "internal error",
		Detail:    err.Error(),
		Phase:     "internal",
		RequestID: requestID,
	}
}

func detail(err error, wrapped error) string {
	if wrapped != nil {
		return wrapped.Error()
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

type traceTimings struct {
	dnsStart     atomic.Int64
	connectStart atomic.Int64
	tlsStart     atomic.Int64
	dnsMS        atomic.Int64
	connectMS    atomic.Int64
	tlsMS        atomic.Int64
	ttfbMS       atomic.Int64
	reused       atomic.Bool
}

func (t *traceTimings) clientTrace(start time.Time) *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		DNSStart: func(info httptrace.DNSStartInfo) {
			t.dnsStart.Store(time.Now().UnixNano())
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			addDuration(&t.dnsMS, t.dnsStart.Swap(0))
		},
		ConnectStart: func(network, addr string) {
			t.connectStart.Store(time.Now().UnixNano())
		},
		ConnectDone: func(network, addr string, err error) {
			addDuration(&t.connectMS, t.connectStart.Swap(0))
		},
		TLSHandshakeStart: func() {
			t.tlsStart.Store(time.Now().UnixNano())
		},
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			addDuration(&t.tlsMS, t.tlsStart.Swap(0))
		},
		GotFirstResponseByte: func() {
			t.ttfbMS.CompareAndSwap(0, elapsedMS(start))
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.reused.Store(info.Reused)
		},
	}
}

func (t *traceTimings) snapshot(start time.Time) requester.Timings {
	return requester.Timings{
		DNSMS:     t.dnsMS.Load(),
		ConnectMS: t.connectMS.Load(),
		TLSMS:     t.tlsMS.Load(),
		TTFBMS:    t.ttfbMS.Load(),
		TotalMS:   elapsedMS(start),
	}
}

func addDuration(dst *atomic.Int64, startNano int64) {
	if startNano == 0 {
		return
	}
	ms := time.Since(time.Unix(0, startNano)).Milliseconds()
	dst.Add(ms)
}

func elapsedMS(start time.Time) int64 {
	return time.Since(start).Milliseconds()
}
