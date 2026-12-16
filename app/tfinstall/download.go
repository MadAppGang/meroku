package tfinstall

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

const (
	maxSumsBytes   = 64 << 10
	maxSigBytes    = 16 << 10
	maxZipBytes    = 256 << 20
	maxBinaryBytes = 768 << 20
	maxRedirects   = 3

	smallFileTimeout = 60 * time.Second
	zipTimeout       = 15 * time.Minute
)

// errNotFound marks a 404 answer, which on SHA256SUMS means no release.
var errNotFound = errors.New("404 Not Found")

func newHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2:     true,
		},
	}
}

// checkRedirect allows at most three redirects, each to https on the same
// host and port as the request it answers.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return fmt.Errorf("more than %d redirects", maxRedirects)
	}
	prev := via[len(via)-1]
	if req.URL.Scheme != "https" {
		return fmt.Errorf("redirect to %s refused: not https", req.URL.Redacted())
	}
	if req.URL.Host != prev.URL.Host {
		return fmt.Errorf("redirect to %s refused: another host than %s", req.URL.Redacted(), prev.URL.Host)
	}
	return nil
}

// get starts a GET of url and checks the status and the announced size.
func (in *Installer) get(ctx context.Context, url string, limit int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", in.userAgent)
	resp, err := in.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, errNotFound
		}
		return nil, fmt.Errorf("status %s", resp.Status)
	}
	if resp.ContentLength > limit {
		resp.Body.Close()
		return nil, fmt.Errorf("%d bytes announced, more than the %d allowed", resp.ContentLength, limit)
	}
	return resp, nil
}

// fetchSmall reads a whole small file into memory under limit.
func (in *Installer) fetchSmall(ctx context.Context, url string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, smallFileTimeout)
	defer cancel()
	resp, err := in.get(ctx, url, limit)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("more than the %d bytes allowed", limit)
	}
	if resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength {
		return nil, fmt.Errorf("received %d bytes of the %d announced", len(data), resp.ContentLength)
	}
	return data, nil
}

// fetchTo streams url into w under limit, reporting progress, and returns the
// byte count.
func (in *Installer) fetchTo(ctx context.Context, url string, limit int64, w io.Writer, progress func(done, total int64)) (int64, error) {
	resp, err := in.get(ctx, url, limit)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	total := resp.ContentLength
	if total < 0 {
		total = -1
	}
	var done int64
	buf := make([]byte, 256<<10)
	body := io.LimitReader(resp.Body, limit+1)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			done += int64(n)
			if done > limit {
				return done, fmt.Errorf("more than the %d bytes allowed", limit)
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				return done, werr
			}
			if progress != nil {
				progress(done, total)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return done, rerr
		}
	}
	if resp.ContentLength >= 0 && done != resp.ContentLength {
		return done, fmt.Errorf("received %d bytes of the %d announced", done, resp.ContentLength)
	}
	return done, nil
}
