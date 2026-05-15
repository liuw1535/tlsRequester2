package engine_test

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"tlsrequester/internal/engine"
	"tlsrequester/pkg/requester"
)

func TestBufferedPreservesNon2xxBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte{0, 1, 2, 3})
	}))
	defer ts.Close()

	eng := engine.New(requester.DefaultClientConfig())
	defer eng.CloseIdleConnections()

	resp, err := eng.Do(context.Background(), requester.Request{URL: ts.URL})
	if err != nil {
		t.Fatalf("Do returned transport error for HTTP 500: %v", err)
	}
	if resp.Status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", resp.Status, http.StatusInternalServerError)
	}
	body, err := base64.StdEncoding.DecodeString(resp.Body)
	if err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if string(body) != string([]byte{0, 1, 2, 3}) {
		t.Fatalf("body = %v, want [0 1 2 3]", body)
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte("late"))
	}))
	defer ts.Close()

	cfg := requester.DefaultClientConfig()
	cfg.DefaultTimeouts.StreamIdleTimeoutMS = 30
	cfg.DefaultTimeouts.ResponseHeaderTimeoutMS = 1000
	eng := engine.New(cfg)
	defer eng.CloseIdleConnections()

	frames := eng.Stream(context.Background(), requester.Request{URL: ts.URL, Stream: true})
	first := <-frames
	if first.Type != "headers" {
		t.Fatalf("first frame type = %q, want headers: %+v", first.Type, first)
	}
	var got requester.StreamFrame
	for frame := range frames {
		if frame.Type == "error" {
			got = frame
			break
		}
	}
	if got.Error == nil || got.Error.Code != "stream_idle_timeout" {
		t.Fatalf("error frame = %+v, want stream_idle_timeout", got)
	}
}

func TestTLSFingerprintAdvertisesHTTP2(t *testing.T) {
	helloCh := make(chan *tls.ClientHelloInfo, 1)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	ts.EnableHTTP2 = true
	ts.TLS = &tls.Config{
		NextProtos: []string{"h2", "http/1.1"},
		GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
			copied := *info
			copied.CipherSuites = append([]uint16(nil), info.CipherSuites...)
			copied.SupportedProtos = append([]string(nil), info.SupportedProtos...)
			select {
			case helloCh <- &copied:
			default:
			}
			return nil, nil
		},
	}
	ts.StartTLS()
	defer ts.Close()

	insecure := true
	cfg := requester.DefaultClientConfig()
	cfg.InsecureSkipVerify = true
	eng := engine.New(cfg)
	defer eng.CloseIdleConnections()

	resp, err := eng.Do(context.Background(), requester.Request{
		URL:                ts.URL,
		TLSProfile:         "chrome",
		InsecureSkipVerify: &insecure,
	})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.TLS.ALPN != "h2" {
		t.Fatalf("ALPN = %q, want h2", resp.TLS.ALPN)
	}
	select {
	case hello := <-helloCh:
		if !contains(hello.SupportedProtos, "h2") || !contains(hello.SupportedProtos, "http/1.1") {
			t.Fatalf("SupportedProtos = %v, want h2 and http/1.1", hello.SupportedProtos)
		}
		if len(hello.CipherSuites) == 0 {
			t.Fatal("ClientHello had no cipher suites")
		}
	case <-time.After(time.Second):
		t.Fatal("server did not capture ClientHello")
	}
}

func TestCustomDNSServerIsUsed(t *testing.T) {
	dnsAddr, stopDNS := startTestDNSServer(t, net.IPv4(127, 0, 0, 1))
	defer stopDNS()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Host, "example.test:") {
			t.Fatalf("Host = %q, want example.test:<port>", r.Host)
		}
		_, _ = w.Write([]byte("dns-ok"))
	}))
	defer ts.Close()

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}

	cfg := requester.DefaultClientConfig()
	cfg.DNS.Servers = []string{dnsAddr}
	cfg.DNS.TimeoutMS = 1000
	eng := engine.New(cfg)
	defer eng.CloseIdleConnections()

	resp, err := eng.Do(context.Background(), requester.Request{
		URL: "http://example.test:" + port + "/",
	})
	if err != nil {
		t.Fatalf("Do with custom DNS: %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Status)
	}
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func startTestDNSServer(t *testing.T, ip net.IP) (string, func()) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen dns: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 512)
		for {
			_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			n, addr, err := conn.ReadFrom(buf)
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					select {
					case <-done:
						return
					default:
						continue
					}
				}
				return
			}
			resp := dnsResponse(buf[:n], ip)
			if len(resp) > 0 {
				_, _ = conn.WriteTo(resp, addr)
			}
		}
	}()
	stop := func() {
		_ = conn.Close()
		<-done
	}
	return conn.LocalAddr().String(), stop
}

func dnsResponse(query []byte, ip net.IP) []byte {
	if len(query) < 12 {
		return nil
	}
	pos := 12
	for pos < len(query) && query[pos] != 0 {
		pos += int(query[pos]) + 1
	}
	if pos+5 > len(query) {
		return nil
	}
	questionEnd := pos + 5
	qtype := binary.BigEndian.Uint16(query[pos+1 : pos+3])
	resp := make([]byte, 0, questionEnd+16)
	resp = append(resp, query[:2]...)
	resp = append(resp, 0x81, 0x80)
	resp = append(resp, 0x00, 0x01)
	if qtype == 1 {
		resp = append(resp, 0x00, 0x01)
	} else {
		resp = append(resp, 0x00, 0x00)
	}
	resp = append(resp, 0x00, 0x00, 0x00, 0x00)
	resp = append(resp, query[12:questionEnd]...)
	if qtype != 1 {
		return resp
	}
	resp = append(resp,
		0xc0, 0x0c,
		0x00, 0x01,
		0x00, 0x01,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x04,
	)
	resp = append(resp, ip.To4()...)
	return resp
}
