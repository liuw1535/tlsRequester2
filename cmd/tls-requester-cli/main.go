package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"tlsrequester/internal/config"
	"tlsrequester/internal/engine"
	"tlsrequester/pkg/requester"
)

func main() {
	configPath := flag.String("config", "", "path to JSON config file")
	method := flag.String("method", "GET", "HTTP method")
	rawURL := flag.String("url", "", "request URL")
	profile := flag.String("profile", "", "TLS profile")
	streamResp := flag.Bool("stream", false, "print NDJSON stream frames")
	insecure := flag.Bool("insecure", false, "skip TLS certificate verification")
	dnsServers := flag.String("dns", "", "comma-separated DNS servers")
	flag.Parse()

	if *rawURL == "" {
		log.Fatal("-url is required")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *dnsServers != "" {
		cfg.Client.DNS.Servers = splitCSV(*dnsServers)
	}
	eng := engine.New(cfg.Client)
	defer eng.CloseIdleConnections()

	req := requester.Request{
		Method:             *method,
		URL:                *rawURL,
		TLSProfile:         *profile,
		Stream:             *streamResp,
		InsecureSkipVerify: insecure,
	}
	if *streamResp {
		enc := json.NewEncoder(os.Stdout)
		for frame := range eng.Stream(context.Background(), req) {
			if err := enc.Encode(frame); err != nil {
				log.Fatal(err)
			}
		}
		return
	}
	resp, err := eng.Do(context.Background(), req)
	if err != nil {
		log.Fatal(err)
	}
	data, _ := json.MarshalIndent(resp, "", "  ")
	fmt.Println(string(data))
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
