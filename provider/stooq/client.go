package stooq

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultBaseURL is Stooq's host.
const DefaultBaseURL = "https://stooq.com"

// ErrDownload reports a download that did not return a symbol's daily history:
// a status other than 200, an HTML page (Stooq answers an automated client it
// does not trust with a browser check), an empty body or one too large to be one
// symbol's history.
var ErrDownload = errors.New("stooq: download failed")

// requestTimeout bounds one download. SPY's whole history is under half a
// megabyte.
const requestTimeout = 2 * time.Minute

// HTTPDoer is what Client sends its request through; *http.Client satisfies it.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// ClientConfig holds Client's dependencies. Stooq needs no credential.
type ClientConfig struct {
	// BaseURL is Stooq's host; empty means DefaultBaseURL. It must be an absolute
	// http or https URL without user information.
	BaseURL string
	// HTTP sends the request; nil means an http.Client with a timeout.
	HTTP HTTPDoer
	// Now stamps each download's retrieval time; nil means time.Now.
	Now func() time.Time
}

// Client downloads a US symbol's whole daily history from Stooq, one request per
// symbol and no retry. It writes nothing.
type Client struct {
	base *url.URL
	http HTTPDoer
	now  func() time.Time
}

// NewClient checks cfg and returns a client.
func NewClient(cfg ClientConfig) (*Client, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	switch {
	case err != nil, u.Host == "", u.Scheme != "https" && u.Scheme != "http":
		return nil, fmt.Errorf("stooq: base URL %q is not an absolute http or https URL", base)
	case u.User != nil:
		return nil, errors.New("stooq: the base URL must not carry user information")
	}
	c := &Client{base: u, http: cfg.HTTP, now: cfg.Now}
	if c.http == nil {
		c.http = &http.Client{Timeout: requestTimeout}
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c, nil
}

// Download is one symbol's daily history as Stooq sent it.
type Download struct {
	// Data is the response body, unchanged.
	Data []byte
	// URL is where it was fetched from.
	URL string
	// File is the name Stooq gives the file, such as "spy_us_d.csv".
	File string
	// RetrievedAt is when the whole body had been received, in UTC.
	RetrievedAt time.Time
}

// DownloadURL is the address of the US symbol's whole daily history (the
// single-symbol download format, which Parse reads).
func (c *Client) DownloadURL(symbol string) string {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/q/d/l/"
	u.RawQuery = url.Values{"s": {strings.ToLower(symbol) + ".us"}, "i": {"d"}}.Encode()
	return u.String()
}

// FetchDaily downloads the whole daily history of the US symbol (such as "SPY")
// in one request. The body is returned unchanged; whether it is Stooq daily data
// is Parse's to say, except that an HTML page, an empty body or a status other
// than 200 is ErrDownload.
func (c *Client) FetchDaily(ctx context.Context, symbol string) (Download, error) {
	if symbol == "" {
		return Download{}, fmt.Errorf("%w: no symbol", ErrUnsupportedSeries)
	}
	address := c.DownloadURL(symbol)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return Download{}, fmt.Errorf("stooq: %w", err)
	}
	req.Header.Set("Accept", "text/csv")
	resp, err := c.http.Do(req)
	if err != nil {
		return Download{}, fmt.Errorf("%w: %s: %w", ErrDownload, address, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Download{}, fmt.Errorf("%w: %s: status %s", ErrDownload, address, resp.Status)
	}
	if media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); media == "text/html" {
		return Download{}, fmt.Errorf("%w: %s: an HTML page, not CSV data (Stooq may be asking for a browser check)", ErrDownload, address)
	}
	data, err := readBounded(resp.Body, address)
	if err != nil {
		return Download{}, fmt.Errorf("%w: %w", ErrDownload, err)
	}
	if len(data) == 0 {
		return Download{}, fmt.Errorf("%w: %s: an empty body", ErrDownload, address)
	}
	return Download{Data: data, URL: address, File: strings.ToLower(symbol) + "_us_d.csv", RetrievedAt: c.now().UTC()}, nil
}
