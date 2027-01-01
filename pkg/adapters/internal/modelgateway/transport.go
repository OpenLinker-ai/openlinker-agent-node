package modelgateway

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
)

const maxCertificateBytes = 4 << 20

func variable(environment []string, names ...string) string {
	for _, name := range names {
		for _, entry := range slices.Backward(environment) {
			if key, value, _ := strings.Cut(entry, "="); key == name && value != "" {
				return value
			}
		}
	}
	return ""
}

func newTransport(environment []string) (*http.Transport, error) {
	proxies := httpproxy.Config{
		HTTPProxy:  variable(environment, "HTTP_PROXY", "http_proxy"),
		HTTPSProxy: variable(environment, "HTTPS_PROXY", "https_proxy"),
		NoProxy:    variable(environment, "NO_PROXY", "no_proxy"),
	}
	for _, address := range []string{proxies.HTTPProxy, proxies.HTTPSProxy} {
		if address != "" && !validProxy(address) {
			return nil, errors.New("the configured HTTP proxy address is invalid")
		}
	}
	roots, err := trustedCertificates(variable(environment, "SSL_CERT_FILE"), variable(environment, "NODE_EXTRA_CA_CERTS"))
	if err != nil {
		return nil, err
	}
	selectProxy := proxies.ProxyFunc()
	return &http.Transport{
		Proxy:               func(r *http.Request) (*url.URL, error) { return selectProxy(r.URL) },
		DialContext:         (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		TLSHandshakeTimeout: 15 * time.Second,
		ForceAttemptHTTP2:   true,
		DisableCompression:  true,
		MaxIdleConnsPerHost: maxParallel,
		IdleConnTimeout:     90 * time.Second,
	}, nil
}

func validProxy(address string) bool {
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	parsed, err := url.Parse(address)
	return err == nil && parsed.Hostname() != "" && slices.Contains([]string{"http", "https", "socks5", "socks5h"}, parsed.Scheme)
}

func trustedCertificates(files ...string) (*x509.CertPool, error) {
	var pool *x509.CertPool
	for _, path := range files {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxCertificateBytes {
			return nil, errors.New("the configured certificate file cannot be read")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, errors.New("the configured certificate file cannot be read")
		}
		if pool == nil {
			if pool, err = x509.SystemCertPool(); err != nil {
				pool = x509.NewCertPool()
			}
		}
		if !pool.AppendCertsFromPEM(raw) {
			return nil, errors.New("the configured certificate file contains no certificate")
		}
	}
	return pool, nil
}
