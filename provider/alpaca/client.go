package alpaca

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// What every request asks for, and what the raw files record.
const (
	// Source names the provider, as in the paths.
	Source = "alpaca"
	// Feed is Alpaca's consolidated feed of all US exchanges (SIP), as opposed to
	// IEX alone.
	Feed = "sip"
	// Adjustment is split and dividend adjustment, explicitly: Alpaca's "all" also
	// adjusts for spin-offs.
	Adjustment = "split,dividend"
	// Timeframe is Alpaca's daily bar.
	Timeframe = "1Day"
	// DefaultBaseURL is Alpaca's market data host.
	DefaultBaseURL = "https://data.alpaca.markets"
	// MinRequestAge is how old a request's end must be: Alpaca's free plan serves
	// SIP history except the latest 15 minutes.
	MinRequestAge = 15 * time.Minute
	// FinalAfter is how long after its stamp (midnight New York) a daily bar is
	// taken as complete: 04:15 New York the next day, when the overnight session
	// that follows its date has ended and the free plan's 15-minute delay has
	// passed (us-equity-overnight-v1, ADR-098). A stamp is a weekday and clocks
	// change on a Sunday, so the 28h15m never spans a change.
	FinalAfter = 28*time.Hour + 15*time.Minute
)

// HistoryStart is where Alpaca's daily history begins: its first SPY bar is
// 2016-01-04, and a request from an earlier date returns the same.
var HistoryStart = time.Date(2016, time.January, 1, 0, 0, 0, 0, time.UTC)

// Errors, classifiable with errors.Is.
var (
	// ErrUnauthorized: the keys were refused (401), or the plan does not permit
	// the request (403, such as SIP data newer than MinRequestAge).
	ErrUnauthorized = errors.New("alpaca: unauthorized")
	// ErrRequest: the request was refused as malformed (400, 404, 422).
	ErrRequest = errors.New("alpaca: bad request")
	// ErrUnavailable: rate limited (429) or a server error (5xx). Not retried.
	ErrUnavailable = errors.New("alpaca: unavailable")
	// ErrResponse: the response is not the bars asked for.
	ErrResponse = errors.New("alpaca: unusable response")
)

// Credential supplies Alpaca's key pair for each request, from wherever the
// transport keeps it; the client never stores it.
type Credential interface {
	Keys(ctx context.Context) (keyID, secretKey string, err error)
}

// ClientConfig is the client's explicit dependencies.
type ClientConfig struct {
	// BaseURL is the market data host: https, or http to a loopback host (tests).
	BaseURL string
	// Credential is required.
	Credential Credential
	// HTTPClient defaults to one that follows no redirect, with a timeout.
	HTTPClient *http.Client
}

// Client fetches daily bars. It is the package's only network-facing type.
type Client struct {
	base       string
	credential Credential
	http       *http.Client
}

// NewClient checks cfg and returns a client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Credential == nil {
		return nil, errors.New("alpaca: no credential")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if err := checkBaseURL(base); err != nil {
		return nil, fmt.Errorf("alpaca: %w", err)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	return &Client{base: base, credential: cfg.Credential, http: hc}, nil
}

// checkBaseURL requires an absolute https URL without userinfo, or http to a
// loopback host, so the keys never travel in clear text.
func checkBaseURL(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return errors.New("base URL is not an absolute URL")
	}
	if u.User != nil {
		return errors.New("base URL must not carry credentials")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if host := u.Hostname(); host == "localhost" || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback() {
			return nil
		}
	}
	return errors.New("base URL must be https (http is allowed only for a loopback host)")
}

// Bar is one daily bar as Alpaca sent it: every number is its JSON text,
// unchanged. T is the stamp, RFC 3339. N (trade count) and VW (volume-weighted
// price) are kept but not used.
type Bar struct {
	T, O, H, L, C, V, N, VW string
}

// DailyRequest asks for every daily bar of Symbol stamped from HistoryStart
// through End, inclusive.
type DailyRequest struct {
	Symbol string
	End    time.Time
}

// pageLimit is the most bars Alpaca returns in one page.
const pageLimit = 10000

// maxPage bounds one response body.
const maxPage = 64 << 20

// FetchDaily returns every bar the request covers, in time order, following
// Alpaca's pages. It does not retry: any failure ends the download.
func (c *Client) FetchDaily(ctx context.Context, req DailyRequest) ([]Bar, error) {
	symbol := strings.TrimSpace(req.Symbol)
	if symbol == "" || strings.ContainsAny(symbol, "/?#% ") {
		return nil, fmt.Errorf("%w: symbol %q", ErrRequest, req.Symbol)
	}
	if !req.End.After(HistoryStart) {
		return nil, fmt.Errorf("%w: end %s is not after %s", ErrRequest, req.End.UTC().Format(time.RFC3339), HistoryStart.Format(time.DateOnly))
	}
	var out []Bar
	token := ""
	for page := 1; ; page++ {
		bars, next, err := c.fetchPage(ctx, symbol, req.End, token)
		if err != nil {
			return nil, fmt.Errorf("alpaca: %s page %d: %w", symbol, page, err)
		}
		out = append(out, bars...)
		if next == "" {
			break
		}
		if next == token {
			return nil, fmt.Errorf("%w: page %d repeats its page token", ErrResponse, page)
		}
		token = next
	}
	for i := 1; i < len(out); i++ {
		if out[i].T <= out[i-1].T { // RFC 3339 in UTC sorts as text
			return nil, fmt.Errorf("%w: bar %s does not follow %s", ErrResponse, out[i].T, out[i-1].T)
		}
	}
	return out, nil
}

type barsResponse struct {
	Bars []struct {
		T  string      `json:"t"`
		O  json.Number `json:"o"`
		H  json.Number `json:"h"`
		L  json.Number `json:"l"`
		C  json.Number `json:"c"`
		V  json.Number `json:"v"`
		N  json.Number `json:"n"`
		VW json.Number `json:"vw"`
	} `json:"bars"`
	Symbol        string  `json:"symbol"`
	NextPageToken *string `json:"next_page_token"`
}

func (c *Client) fetchPage(ctx context.Context, symbol string, end time.Time, token string) ([]Bar, string, error) {
	q := url.Values{}
	q.Set("timeframe", Timeframe)
	q.Set("feed", Feed)
	q.Set("adjustment", Adjustment)
	q.Set("start", HistoryStart.Format(time.RFC3339))
	q.Set("end", end.UTC().Format(time.RFC3339))
	q.Set("limit", fmt.Sprint(pageLimit))
	q.Set("sort", "asc")
	if token != "" {
		q.Set("page_token", token)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v2/stocks/"+url.PathEscape(symbol)+"/bars?"+q.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	keyID, secret, err := c.credential.Keys(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("credential: %w", err)
	}
	if keyID == "" || secret == "" {
		return nil, "", fmt.Errorf("%w: the key pair is not set", ErrUnauthorized)
	}
	httpReq.Header.Set("APCA-API-KEY-ID", keyID)
	httpReq.Header.Set("APCA-API-SECRET-KEY", secret)
	httpReq.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, "", scrub(err, keyID, secret)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPage+1))
	if err != nil {
		return nil, "", scrub(err, keyID, secret)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", scrub(statusError(resp.StatusCode, body), keyID, secret)
	}
	if len(body) > maxPage {
		return nil, "", fmt.Errorf("%w: a page is larger than %d bytes", ErrResponse, maxPage)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var r barsResponse
	if err := dec.Decode(&r); err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrResponse, err)
	}
	if r.Symbol != symbol {
		return nil, "", fmt.Errorf("%w: bars of %q, asked for %q", ErrResponse, r.Symbol, symbol)
	}
	out := make([]Bar, 0, len(r.Bars))
	for _, b := range r.Bars {
		bar := Bar{T: b.T, O: b.O.String(), H: b.H.String(), L: b.L.String(), C: b.C.String(), V: b.V.String(), N: b.N.String(), VW: b.VW.String()}
		if bar.T == "" || bar.O == "" || bar.H == "" || bar.L == "" || bar.C == "" || bar.V == "" {
			return nil, "", fmt.Errorf("%w: a bar lacks a field: %+v", ErrResponse, bar)
		}
		if strings.ContainsAny(bar.T, ",\r\n") {
			return nil, "", fmt.Errorf("%w: stamp %q", ErrResponse, bar.T)
		}
		out = append(out, bar)
	}
	next := ""
	if r.NextPageToken != nil {
		next = *r.NextPageToken
	}
	return out, next, nil
}

// statusError classifies a refused request, with an excerpt of Alpaca's message.
func statusError(status int, body []byte) error {
	excerpt := strings.TrimSpace(string(body))
	if len(excerpt) > 512 {
		excerpt = excerpt[:512]
	}
	var kind error
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = ErrUnauthorized
	case status == http.StatusTooManyRequests || status >= 500:
		kind = ErrUnavailable
	case status >= 400:
		kind = ErrRequest
	default:
		kind = ErrResponse
	}
	return fmt.Errorf("%w: http %d: %s", kind, status, excerpt)
}

// scrub replaces either key in err's text, a backstop: no key is ever put in an
// error, but a transport could echo one.
func scrub(err error, secrets ...string) error {
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
	}
	if msg == err.Error() {
		return err
	}
	return &scrubbed{msg: msg, cause: err}
}

type scrubbed struct {
	msg   string
	cause error
}

func (e *scrubbed) Error() string        { return e.msg }
func (e *scrubbed) Is(target error) bool { return errors.Is(e.cause, target) }
