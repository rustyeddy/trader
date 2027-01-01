package databento

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

// What the requests ask for, and what the raw files record.
const (
	// Source names the provider, as in the paths.
	Source = "databento"
	// Dataset is CME's Globex market by order data.
	Dataset = "GLBX.MDP3"
	// Schema names the raw format, in each raw file's first line.
	Schema = "databento-csv-v1"
	// DefaultBaseURL is Databento's historical API host.
	DefaultBaseURL = "https://hist.databento.com"
)

// Databento's schemas that are downloaded.
const (
	SchemaBars       = "ohlcv-1h"
	SchemaDefinition = "definition"
	SchemaStatus     = "status"
)

// DatasetStart is the first day GLBX.MDP3 has.
var DatasetStart = time.Date(2010, time.June, 6, 0, 0, 0, 0, time.UTC)

// stypeIn is how the requests name the contract: by CME's own symbol.
const stypeIn = "raw_symbol"

// Errors, classifiable with errors.Is.
var (
	// ErrUnauthorized: the key was refused (401, 403).
	ErrUnauthorized = errors.New("databento: unauthorized")
	// ErrUnavailable: rate limited (429) or a server error (5xx). Not retried.
	ErrUnavailable = errors.New("databento: unavailable")
	// ErrRequest: the request was refused (any other 4xx), or cannot be made.
	ErrRequest = errors.New("databento: bad request")
	// ErrResponse: the response cannot be used.
	ErrResponse = errors.New("databento: unusable response")
)

// Credential supplies the API key for each request, from wherever the transport
// keeps it; the client never stores it.
type Credential interface {
	Key(ctx context.Context) (string, error)
}

// ClientConfig is the client's explicit dependencies.
type ClientConfig struct {
	// BaseURL is the historical API host: https, or http to a loopback host (tests).
	BaseURL string
	// Credential is required.
	Credential Credential
	// HTTPClient is optional. The client uses a copy of it that follows no
	// redirect and whose timeout is at most five minutes.
	HTTPClient *http.Client
}

// Client quotes and fetches records. It is the package's only network-facing type.
type Client struct {
	base       string
	credential Credential
	http       *http.Client
}

// NewClient checks cfg and returns a client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Credential == nil {
		return nil, errors.New("databento: no credential")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if err := checkBaseURL(base); err != nil {
		return nil, fmt.Errorf("databento: %w", err)
	}
	var hc http.Client
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	}
	// A followed 307 or 308 would send the billed POST again.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if hc.Timeout <= 0 || hc.Timeout > timeout {
		hc.Timeout = timeout
	}
	return &Client{base: base, credential: cfg.Credential, http: &hc}, nil
}

// checkBaseURL requires an absolute https URL without userinfo, or http to a
// loopback host, so the key never travels in clear text.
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

// Request asks for the records of one schema of one contract over [Start, End).
type Request struct {
	Contract   marketdata.FuturesContract
	Schema     string
	Start, End time.Time
}

// Response is one billed response.
type Response struct {
	// Body is the response exactly as received.
	Body []byte
	// Status is 200, or 206 when Databento resolved the symbols only partly.
	Status int
	// Warnings are the X-Warning header's: days whose data is degraded or missing,
	// and an empty result.
	Warnings []string
}

const (
	// maxBody bounds a data response.
	maxBody = 64 << 20
	// maxShort bounds a quote or an error body.
	maxShort = 64 << 10
	// maxExcerpt is how much of an error body an error quotes.
	maxExcerpt = 512
)

// timeout bounds one request, its body included.
const timeout = 5 * time.Minute

// jsonAmount is the grammar of a non-negative JSON number.
var jsonAmount = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// jsonSpace is the white space JSON allows around a value.
const jsonSpace = " \t\r\n"

// form is the fields both requests send.
func (r Request) form() (url.Values, error) {
	raw := RawSymbol(r.Contract)
	if raw == "" {
		return nil, fmt.Errorf("%w: no contract", ErrRequest)
	}
	switch r.Schema {
	case SchemaBars, SchemaDefinition, SchemaStatus:
	default:
		return nil, fmt.Errorf("%w: schema %q", ErrRequest, r.Schema)
	}
	if !r.End.After(r.Start) {
		return nil, fmt.Errorf("%w: the range is empty", ErrRequest)
	}
	v := url.Values{}
	v.Set("dataset", Dataset)
	v.Set("symbols", raw)
	v.Set("schema", r.Schema)
	v.Set("start", r.Start.UTC().Format(time.RFC3339))
	v.Set("end", r.End.UTC().Format(time.RFC3339))
	v.Set("stype_in", stypeIn)
	return v, nil
}

// Cost returns Databento's price of the request in US dollars, as the exact text
// of the number it answers with (metadata.get_cost). It is free.
func (c *Client) Cost(ctx context.Context, req Request) (string, error) {
	v, err := req.form()
	if err != nil {
		return "", err
	}
	resp, secrets, err := c.do(ctx, http.MethodGet, "/v0/metadata.get_cost?"+v.Encode(), nil)
	if err != nil {
		return "", fmt.Errorf("databento: cost of %s: %w", req.Schema, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("databento: cost of %s: %w", req.Schema, statusError(resp, secrets))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxShort+1))
	if err != nil {
		return "", scrub(fmt.Errorf("%w: cost of %s: %w", ErrResponse, req.Schema, err), secrets...)
	}
	text := strings.Trim(string(body), jsonSpace)
	if len(body) > maxShort || !jsonAmount.MatchString(text) {
		return "", fmt.Errorf("%w: cost of %s is not a non-negative number: %q", ErrResponse, req.Schema, excerpt(body, secrets))
	}
	// A resource limit, not one of syntax: big.Rat, which the cost is summed
	// with, refuses an exponent too large to hold.
	if _, ok := new(big.Rat).SetString(text); !ok {
		return "", fmt.Errorf("%w: cost of %s is too large to compute with: %q", ErrResponse, req.Schema, excerpt(body, secrets))
	}
	return text, nil
}

// Fetch downloads the request's records as CSV (timeseries.get_range). Databento
// bills it, so it is never retried. A body that cannot be read whole returns no
// data.
func (c *Client) Fetch(ctx context.Context, req Request) (Response, error) {
	v, err := req.form()
	if err != nil {
		return Response{}, err
	}
	v.Set("encoding", "csv")
	v.Set("compression", "none")
	v.Set("stype_out", "instrument_id")
	v.Set("pretty_px", "true")
	v.Set("pretty_ts", "true")
	v.Set("map_symbols", "true")
	resp, secrets, err := c.do(ctx, http.MethodPost, "/v0/timeseries.get_range", v)
	if err != nil {
		return Response{}, fmt.Errorf("databento: %s: %w", req.Schema, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return Response{}, fmt.Errorf("databento: %s: %w", req.Schema, statusError(resp, secrets))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return Response{}, scrub(fmt.Errorf("%w: %s: reading the body: %w", ErrResponse, req.Schema, err), secrets...)
	}
	if len(body) > maxBody {
		return Response{}, fmt.Errorf("%w: %s is larger than %d bytes", ErrResponse, req.Schema, maxBody)
	}
	return Response{Body: body, Status: resp.StatusCode, Warnings: warnings(resp.Header, secrets)}, nil
}

// Scrub removes the key and its Basic encoding from err's text, keeping its
// classification. It is for errors made from a response body, saved or new,
// which quote what Databento sent. When the key cannot be had to look for, the
// text is withheld.
func (c *Client) Scrub(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	key, kerr := c.credential.Key(context.WithoutCancel(ctx))
	if key == "" {
		if kerr == nil {
			kerr = errors.New("the key is not set")
		}
		return &scrubbed{msg: "databento: error text withheld, the key to redact from it is unavailable: " + kerr.Error(), cause: err}
	}
	secrets := secretsOf(key)
	// An error quotes a value with %q, which may escape it.
	for _, s := range secretsOf(key) {
		quoted := strconv.Quote(s)
		secrets = append(secrets, quoted[1:len(quoted)-1])
	}
	return scrub(err, secrets...)
}

// secretsOf is the texts that give the key away: itself and its Basic encoding.
func secretsOf(key string) []string {
	return []string{key, base64.StdEncoding.EncodeToString([]byte(key + ":"))}
}

// do sends one request with the key as HTTP Basic user name and no password. It
// returns the texts that must never appear in an error.
func (c *Client) do(ctx context.Context, method, path string, form url.Values) (*http.Response, []string, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, nil, err
	}
	key, err := c.credential.Key(ctx)
	// A key returned beside an error is still a secret.
	var secrets []string
	if key != "" {
		secrets = secretsOf(key)
	}
	if err != nil {
		return nil, nil, scrub(fmt.Errorf("credential: %w", err), secrets...)
	}
	if key == "" {
		return nil, nil, fmt.Errorf("%w: the key is not set", ErrUnauthorized)
	}
	httpReq.SetBasicAuth(key, "")
	if form != nil {
		httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, nil, scrub(err, secrets...)
	}
	return resp, secrets, nil
}

// warnings reads the X-Warning header, a JSON array of strings. A value that is
// not one is kept as its raw text.
func warnings(h http.Header, secrets []string) []string {
	var out []string
	for _, value := range h.Values("X-Warning") {
		for _, w := range warningList(value) {
			out = append(out, redact(w, secrets))
		}
	}
	return out
}

// warningList is the strings of one header value, or the value itself when it is
// not an array of strings: null, and a null element, are neither.
func warningList(value string) []string {
	var list []*string
	if err := json.Unmarshal([]byte(value), &list); err != nil || list == nil || slices.Contains(list, nil) {
		return []string{value}
	}
	out := make([]string, len(list))
	for i, w := range list {
		out[i] = *w
	}
	return out
}

// statusError classifies a refused request, with an excerpt of Databento's
// message.
func statusError(resp *http.Response, secrets []string) error {
	// What could not be read is left out: the status says enough.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxShort))
	status := resp.StatusCode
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
	return scrub(fmt.Errorf("%w: http %d: %s", kind, status, excerpt(body, secrets)), secrets...)
}

// excerpt is the start of a body. It redacts before it cuts, so a cut never
// leaves part of a secret behind.
func excerpt(body []byte, secrets []string) string {
	s := strings.TrimSpace(redact(string(body), secrets))
	if len(s) > maxExcerpt {
		s = s[:maxExcerpt]
	}
	return s
}

func redact(s string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return s
}

// scrub replaces any secret in err's text, a backstop: none is ever put in an
// error, but a transport or a server could echo one.
func scrub(err error, secrets ...string) error {
	msg := redact(err.Error(), secrets)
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
