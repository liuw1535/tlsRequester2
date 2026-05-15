package fingerprint

import (
	"crypto/tls"
	"fmt"
	"strings"

	utls "github.com/refraction-networking/utls"

	"tlsrequester/pkg/requester"
)

type Profile struct {
	Name       string
	ClientID   utls.ClientHelloID
	ALPN       []string
	SupportsH2 bool
}

func Lookup(name string, randomizeExtensionOrder bool) (Profile, error) {
	n := normalize(name)
	if randomizeExtensionOrder || n == "randomized" || n == "random" {
		return Profile{
			Name:       "randomized",
			ClientID:   utls.HelloRandomizedALPN,
			ALPN:       []string{"h2", "http/1.1"},
			SupportsH2: true,
		}, nil
	}
	switch n {
	case "", "chrome", "chrome_120", "chrome_120+", "chrome_124":
		return Profile{Name: "chrome", ClientID: utls.HelloChrome_Auto, ALPN: []string{"h2", "http/1.1"}, SupportsH2: true}, nil
	case "firefox":
		return Profile{Name: "firefox", ClientID: utls.HelloFirefox_Auto, ALPN: []string{"h2", "http/1.1"}, SupportsH2: true}, nil
	case "ios_safari", "ios":
		return Profile{Name: "ios_safari", ClientID: utls.HelloIOS_Auto, ALPN: []string{"h2", "http/1.1"}, SupportsH2: true}, nil
	case "safari":
		return Profile{Name: "safari", ClientID: utls.HelloSafari_Auto, ALPN: []string{"h2", "http/1.1"}, SupportsH2: true}, nil
	case "edge":
		return Profile{Name: "edge", ClientID: utls.HelloEdge_Auto, ALPN: []string{"h2", "http/1.1"}, SupportsH2: true}, nil
	case "chrome_android", "android":
		return Profile{Name: "chrome_android", ClientID: utls.HelloAndroid_11_OkHttp, ALPN: []string{"h2", "http/1.1"}, SupportsH2: true}, nil
	case "golang":
		return Profile{Name: "golang", ClientID: utls.HelloGolang, ALPN: []string{"h2", "http/1.1"}, SupportsH2: true}, nil
	default:
		return Profile{}, fmt.Errorf("unknown tls profile %q", name)
	}
}

func normalize(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	name = strings.ReplaceAll(name, "-", "_")
	return name
}

func ApplyCustom(cfg *utls.Config, custom *requester.TLSCustom) error {
	if custom == nil {
		return nil
	}
	if len(custom.ALPN) > 0 {
		cfg.NextProtos = append([]string(nil), custom.ALPN...)
	}
	if custom.MinVersion != "" {
		v, err := tlsVersion(custom.MinVersion)
		if err != nil {
			return err
		}
		cfg.MinVersion = v
	}
	if custom.MaxVersion != "" {
		v, err := tlsVersion(custom.MaxVersion)
		if err != nil {
			return err
		}
		cfg.MaxVersion = v
	}
	if len(custom.CipherSuites) > 0 {
		suites, err := cipherSuites(custom.CipherSuites)
		if err != nil {
			return err
		}
		cfg.CipherSuites = suites
	}
	if len(custom.Curves) > 0 {
		curves, err := curveIDs(custom.Curves)
		if err != nil {
			return err
		}
		cfg.CurvePreferences = curves
	}
	return nil
}

func tlsVersion(v string) (uint16, error) {
	switch normalize(v) {
	case "1.0", "tls1.0", "tls_1_0":
		return tls.VersionTLS10, nil
	case "1.1", "tls1.1", "tls_1_1":
		return tls.VersionTLS11, nil
	case "1.2", "tls1.2", "tls_1_2":
		return tls.VersionTLS12, nil
	case "1.3", "tls1.3", "tls_1_3":
		return tls.VersionTLS13, nil
	default:
		return 0, fmt.Errorf("unsupported tls version %q", v)
	}
}

func cipherSuites(names []string) ([]uint16, error) {
	out := make([]uint16, 0, len(names))
	for _, name := range names {
		switch strings.ToUpper(strings.TrimSpace(name)) {
		case "TLS_AES_128_GCM_SHA256":
			out = append(out, tls.TLS_AES_128_GCM_SHA256)
		case "TLS_AES_256_GCM_SHA384":
			out = append(out, tls.TLS_AES_256_GCM_SHA384)
		case "TLS_CHACHA20_POLY1305_SHA256":
			out = append(out, tls.TLS_CHACHA20_POLY1305_SHA256)
		case "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256":
			out = append(out, tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256)
		case "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256":
			out = append(out, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256)
		case "TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384":
			out = append(out, tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384)
		case "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384":
			out = append(out, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384)
		case "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256":
			out = append(out, tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256)
		case "TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256":
			out = append(out, tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256)
		default:
			return nil, fmt.Errorf("unsupported cipher suite %q", name)
		}
	}
	return out, nil
}

func curveIDs(names []string) ([]utls.CurveID, error) {
	out := make([]utls.CurveID, 0, len(names))
	for _, name := range names {
		switch normalize(name) {
		case "x25519":
			out = append(out, utls.X25519)
		case "p256", "curvep256", "secp256r1":
			out = append(out, utls.CurveP256)
		case "p384", "curvep384", "secp384r1":
			out = append(out, utls.CurveP384)
		case "p521", "curvep521", "secp521r1":
			out = append(out, utls.CurveP521)
		default:
			return nil, fmt.Errorf("unsupported curve %q", name)
		}
	}
	return out, nil
}
