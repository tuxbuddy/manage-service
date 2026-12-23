package tuxbuddy

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"os"
)

// WithCAFile pins an HTTPS client's trust roots to one PEM bundle (at most
// 1 MiB), including on platforms whose native trust store ignores environment
// variables. It verifies hostnames and validity periods. Recreate the client
// after replacing the bundle. Do not combine with WithHTTPClient.
func WithCAFile(file string) Option {
	return func(c *Client) error {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok || base == nil || c.transportSet {
			return ErrInvalidArgument
		}
		invalid := fmt.Errorf("%w: invalid HTTPS CA bundle", ErrInvalidArgument)
		f, err := os.Open(file)
		if err != nil {
			return invalid
		}
		defer func() { _ = f.Close() }()
		const size = 1 << 20
		b, err := io.ReadAll(io.LimitReader(f, size+1))
		pool := x509.NewCertPool()
		if err != nil || len(b) > size || !pool.AppendCertsFromPEM(b) {
			return invalid
		}
		tr := base.Clone()
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		c.http.Transport = tr
		c.transportSet = true
		c.customCA = true
		return nil
	}
}
