package transport

import (
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"tlsrequester/internal/transport/utlsdialer"
)

const (
	chromeInitialWindowSize = 6291456
	chromeConnectionWindow  = 15728640
	defaultH2MaxFrameSize   = 16384
	defaultChromeUA         = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
)

type browserH2Transport struct {
	dialer         *utlsdialer.Dialer
	autoDecompress bool
}

func newBrowserH2Transport(dialer *utlsdialer.Dialer, autoDecompress bool) *browserH2Transport {
	return &browserH2Transport{
		dialer:         dialer,
		autoDecompress: autoDecompress,
	}
}

func (t *browserH2Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return nil, fmt.Errorf("%w: browser h2 requires https", utlsdialer.ErrALPNMismatch)
	}
	addr := canonicalRequestAddr(req.URL)
	conn, err := t.dialer.DialTLSContext(req.Context(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	trace := httptrace.ContextClientTrace(req.Context())
	if trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{Conn: conn})
	}
	cc := &browserH2Conn{
		conn:           conn,
		fr:             http2.NewFramer(conn, conn),
		req:            req,
		trace:          trace,
		autoDecompress: t.autoDecompress,
	}
	cc.fr.ReadMetaHeaders = hpack.NewDecoder(chromeInitialWindowSize, nil)
	if err := cc.writeRequest(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return cc.readResponse()
}

func (t *browserH2Transport) CloseIdleConnections() {}

type browserH2Conn struct {
	conn           net.Conn
	fr             *http2.Framer
	req            *http.Request
	trace          *httptrace.ClientTrace
	autoDecompress bool
	writeMu        sync.Mutex
	resp           *http.Response
}

func (c *browserH2Conn) writeRequest() error {
	if _, err := io.WriteString(c.conn, http2.ClientPreface); err != nil {
		return err
	}
	if err := c.writeSettings(
		http2.Setting{ID: http2.SettingHeaderTableSize, Val: 65536},
		http2.Setting{ID: http2.SettingEnablePush, Val: 0},
		http2.Setting{ID: http2.SettingInitialWindowSize, Val: chromeInitialWindowSize},
		http2.Setting{ID: http2.SettingMaxHeaderListSize, Val: 262144},
	); err != nil {
		return err
	}
	if err := c.writeWindowUpdate(0, chromeConnectionWindow-65535); err != nil {
		return err
	}
	headerBlock, err := encodeChromeHeaderBlock(c.req)
	if err != nil {
		return err
	}
	hasBody := c.req.Body != nil && c.req.Body != http.NoBody
	if c.trace != nil && c.trace.WroteHeaders != nil {
		c.trace.WroteHeaders()
	}
	if err := c.writeHeaders(http2.HeadersFrameParam{
		StreamID:      1,
		BlockFragment: headerBlock,
		EndStream:     !hasBody,
		EndHeaders:    true,
	}); err != nil {
		return err
	}
	if hasBody {
		if err := c.writeBody(); err != nil {
			return err
		}
	}
	if c.trace != nil && c.trace.WroteRequest != nil {
		c.trace.WroteRequest(httptrace.WroteRequestInfo{})
	}
	return nil
}

func (c *browserH2Conn) writeBody() error {
	defer c.req.Body.Close()
	buf := make([]byte, defaultH2MaxFrameSize)
	for {
		n, readErr := c.req.Body.Read(buf)
		if n > 0 {
			end := readErr == io.EOF
			if err := c.writeData(1, end, buf[:n]); err != nil {
				return err
			}
			if end {
				return nil
			}
		}
		if readErr == io.EOF {
			return c.writeData(1, true, nil)
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (c *browserH2Conn) readResponse() (*http.Response, error) {
	bodyR, bodyW := io.Pipe()
	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go c.readLoop(bodyW, respCh, errCh)
	select {
	case resp := <-respCh:
		body := &browserH2Body{ReadCloser: bodyR, conn: c.conn}
		if resp.Uncompressed {
			resp.Body = &lazyGzipBody{body: body}
		} else {
			resp.Body = body
		}
		return resp, nil
	case err := <-errCh:
		_ = bodyR.Close()
		_ = c.conn.Close()
		return nil, err
	case <-c.req.Context().Done():
		_ = bodyR.Close()
		_ = c.conn.Close()
		return nil, c.req.Context().Err()
	}
}

func (c *browserH2Conn) readLoop(bodyW *io.PipeWriter, respCh chan<- *http.Response, errCh chan<- error) {
	defer c.conn.Close()
	responseSent := false
	for {
		frame, err := c.fr.ReadFrame()
		if err != nil {
			if !responseSent {
				errCh <- err
				return
			}
			_ = bodyW.CloseWithError(err)
			return
		}
		switch f := frame.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = c.writeSettingsAck()
			}
		case *http2.PingFrame:
			if !f.IsAck() {
				_ = c.writePingAck(f.Data)
			}
		case *http2.MetaHeadersFrame:
			if f.StreamID != 1 {
				continue
			}
			if !responseSent {
				resp, err := c.responseFromHeaders(f)
				if err != nil {
					errCh <- err
					_ = bodyW.CloseWithError(err)
					return
				}
				responseSent = true
				c.resp = resp
				if c.trace != nil && c.trace.GotFirstResponseByte != nil {
					c.trace.GotFirstResponseByte()
				}
				respCh <- resp
				if f.StreamEnded() {
					_ = bodyW.Close()
					return
				}
				continue
			}
			if c.resp != nil {
				c.resp.Trailer = headerFromFields(f.Fields)
			}
			if f.StreamEnded() {
				_ = bodyW.Close()
				return
			}
		case *http2.DataFrame:
			if f.StreamID != 1 {
				continue
			}
			data := f.Data()
			if len(data) > 0 {
				if _, err := bodyW.Write(data); err != nil {
					return
				}
				_ = c.writeWindowUpdate(0, uint32(len(data)))
				_ = c.writeWindowUpdate(1, uint32(len(data)))
			}
			if f.StreamEnded() {
				_ = bodyW.Close()
				return
			}
		case *http2.GoAwayFrame:
			err := fmt.Errorf("http2 goaway: %v", f.ErrCode)
			if !responseSent {
				errCh <- err
				return
			}
			_ = bodyW.CloseWithError(err)
			return
		case *http2.RSTStreamFrame:
			if f.StreamID == 1 {
				err := fmt.Errorf("http2 stream reset: %v", f.ErrCode)
				if !responseSent {
					errCh <- err
					return
				}
				_ = bodyW.CloseWithError(err)
				return
			}
		}
	}
}

func (c *browserH2Conn) responseFromHeaders(f *http2.MetaHeadersFrame) (*http.Response, error) {
	status := 0
	headers := make(http.Header)
	for _, field := range f.Fields {
		if field.Name == ":status" {
			n, err := strconv.Atoi(field.Value)
			if err != nil {
				return nil, err
			}
			status = n
			continue
		}
		if strings.HasPrefix(field.Name, ":") {
			continue
		}
		headers.Add(http.CanonicalHeaderKey(field.Name), field.Value)
	}
	if status == 0 {
		return nil, fmt.Errorf("http2 response missing :status")
	}
	resp := &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Proto:         "HTTP/2.0",
		ProtoMajor:    2,
		ProtoMinor:    0,
		Header:        headers,
		Trailer:       make(http.Header),
		Request:       c.req,
		ContentLength: contentLength(headers),
	}
	if c.autoDecompress && strings.EqualFold(headers.Get("Content-Encoding"), "gzip") {
		resp.Header.Del("Content-Encoding")
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
		resp.Uncompressed = true
	}
	resp.TLS = &tls.ConnectionState{NegotiatedProtocol: "h2"}
	return resp, nil
}

func (c *browserH2Conn) writeSettings(settings ...http2.Setting) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.fr.WriteSettings(settings...)
}

func (c *browserH2Conn) writeSettingsAck() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.fr.WriteSettingsAck()
}

func (c *browserH2Conn) writeWindowUpdate(streamID uint32, inc uint32) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.fr.WriteWindowUpdate(streamID, inc)
}

func (c *browserH2Conn) writeHeaders(p http2.HeadersFrameParam) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.fr.WriteHeaders(p)
}

func (c *browserH2Conn) writeData(streamID uint32, endStream bool, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.fr.WriteData(streamID, endStream, data)
}

func (c *browserH2Conn) writePingAck(data [8]byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.fr.WritePing(true, data)
}

type browserH2Body struct {
	io.ReadCloser
	conn net.Conn
	once sync.Once
}

func (b *browserH2Body) Close() error {
	var err error
	b.once.Do(func() {
		err = b.ReadCloser.Close()
		_ = b.conn.Close()
	})
	return err
}

type lazyGzipBody struct {
	body *browserH2Body
	gz   *gzip.Reader
	err  error
}

func (b *lazyGzipBody) Read(p []byte) (int, error) {
	if b.gz == nil && b.err == nil {
		b.gz, b.err = gzip.NewReader(b.body)
	}
	if b.err != nil {
		return 0, b.err
	}
	return b.gz.Read(p)
}

func (b *lazyGzipBody) Close() error {
	if b.gz != nil {
		_ = b.gz.Close()
	}
	return b.body.Close()
}

func encodeChromeHeaderBlock(req *http.Request) ([]byte, error) {
	var buf bytes.Buffer
	enc := hpack.NewEncoder(&buf)
	for _, field := range chromePseudoHeaders(req) {
		if err := enc.WriteField(field); err != nil {
			return nil, err
		}
	}
	for _, field := range chromeRegularHeaders(req) {
		if err := enc.WriteField(field); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func chromePseudoHeaders(req *http.Request) []hpack.HeaderField {
	path := req.URL.RequestURI()
	if path == "" {
		path = "/"
	}
	return []hpack.HeaderField{
		{Name: ":method", Value: req.Method},
		{Name: ":authority", Value: authority(req)},
		{Name: ":scheme", Value: req.URL.Scheme},
		{Name: ":path", Value: path},
	}
}

func chromeRegularHeaders(req *http.Request) []hpack.HeaderField {
	values := make(map[string][]string)
	for key, vals := range req.Header {
		name := strings.ToLower(key)
		if skipH2Header(name) {
			continue
		}
		for _, val := range vals {
			if val == "" {
				continue
			}
			values[name] = append(values[name], val)
		}
	}
	if _, ok := values["user-agent"]; !ok {
		values["user-agent"] = []string{defaultChromeUA}
	}
	if _, ok := values["accept"]; !ok {
		values["accept"] = []string{"*/*"}
	}
	if _, ok := values["accept-language"]; !ok {
		values["accept-language"] = []string{"en-US,en;q=0.9"}
	}
	if req.Body != nil && req.Body != http.NoBody {
		if _, ok := values["content-length"]; !ok && req.ContentLength > 0 {
			values["content-length"] = []string{strconv.FormatInt(req.ContentLength, 10)}
		}
	}
	order := []string{
		"pragma",
		"cache-control",
		"sec-ch-ua",
		"sec-ch-ua-mobile",
		"sec-ch-ua-platform",
		"upgrade-insecure-requests",
		"user-agent",
		"accept",
		"sec-fetch-site",
		"sec-fetch-mode",
		"sec-fetch-user",
		"sec-fetch-dest",
		"referer",
		"content-type",
		"content-length",
		"accept-encoding",
		"accept-language",
		"priority",
	}
	out := make([]hpack.HeaderField, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, name := range order {
		if vals, ok := values[name]; ok {
			for _, val := range vals {
				out = append(out, hpack.HeaderField{Name: name, Value: val})
			}
			seen[name] = true
		}
	}
	for name, vals := range values {
		if seen[name] {
			continue
		}
		for _, val := range vals {
			out = append(out, hpack.HeaderField{Name: name, Value: val})
		}
	}
	return out
}

func skipH2Header(name string) bool {
	switch name {
	case "connection", "host", "http2-settings", "keep-alive", "proxy-connection", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return strings.HasPrefix(name, ":")
	}
}

func authority(req *http.Request) string {
	if req.Host != "" {
		return req.Host
	}
	return req.URL.Host
}

func canonicalRequestAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func headerFromFields(fields []hpack.HeaderField) http.Header {
	h := make(http.Header)
	for _, field := range fields {
		if strings.HasPrefix(field.Name, ":") {
			continue
		}
		h.Add(http.CanonicalHeaderKey(field.Name), field.Value)
	}
	return h
}

func contentLength(headers http.Header) int64 {
	if value := headers.Get("Content-Length"); value != "" {
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			return n
		}
	}
	return -1
}
