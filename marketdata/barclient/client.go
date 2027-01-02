package barclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
)

const (
	defaultTimeout = 30 * time.Second
	maxBody        = 64 << 20 // bytes read from one response
	maxErrBody     = 64 << 10
	maxPages       = 10000
)

// Request names the series and range to read.
type Request struct {
	Instrument, Interval string
	// Source is the provider; empty lets the server choose its default.
	Source string
	// From (inclusive) and To (exclusive) bound the bars' opening time.
	From, To time.Time
	// AsOf, when set, keeps only bars available at that instant; any bar the server
	// returns that is later is refused. When earlier than now, the server's coverage
	// state judges only what was due by it (#848): missing bars available by then
	// and months starting by then. Bad records still count by whole month, and the
	// files held now are judged. Completeness, and so Strict, still counts later
	// gaps and months.
	AsOf time.Time
	// Strict asks for a complete range (partial=false) and fails with ErrIncomplete
	// unless every page's coverage reports complete. Otherwise an incomplete range
	// is returned with Result.Complete false.
	Strict bool
	// AsRecorded asks for every observation (session=as_recorded), a diagnostic.
	// The default is the server's: the regular session, without the quote bars of
	// the weekly close.
	AsRecorded bool
	// Switch and Adjustment choose how a continuous futures series is read
	// (ADR-104): instrument ES or MES. Each is independent, and empty takes the
	// server's default, which Result.Continuity names.
	Switch     marketdata.SwitchRule
	Adjustment marketdata.PriceAdjustment
}

// Client reads bars from a Trader server. The zero HTTP uses a client with a
// timeout. Redirects are never followed, so a token is sent only to BaseURL.
type Client struct {
	BaseURL string
	// Token, when set, is sent as a bearer token. It never appears in an error.
	Token string
	HTTP  *http.Client
}

// Bars reads every page of the range and returns them as one validated Result, or
// an error and an empty Result: a partial result is never returned. Each page must
// describe the requested series and range, and all pages must agree on the series'
// data.version and data.snapshot_fingerprint (ErrVersionChanged otherwise). A range
// refused for its data (incomplete, none held, or not one series) is a
// *CoverageError, which has its coverage state.
func (c Client) Bars(ctx context.Context, req Request) (Result, error) {
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	// As the server reads them, so that what it names back compares equal.
	req.Switch = marketdata.SwitchRule(strings.ToLower(strings.TrimSpace(string(req.Switch))))
	req.Adjustment = marketdata.PriceAdjustment(strings.ToLower(strings.TrimSpace(string(req.Adjustment))))
	// Parse before appending the path, and never put the URL in an error: it may
	// carry credentials the consumer logs.
	base, err := url.Parse(c.BaseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || strings.Contains(c.BaseURL, "#") {
		return Result{}, errors.New("barclient: invalid BaseURL: want http(s)://host[/path] without credentials, query or fragment")
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/v1/marketdata/bars"
	base.RawPath = ""
	hc := http.Client{Timeout: defaultTimeout}
	if c.HTTP != nil {
		hc = *c.HTTP
		if hc.Timeout == 0 {
			hc.Timeout = defaultTimeout
		}
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	q := url.Values{
		"instrument": {req.Instrument}, "interval": {req.Interval},
		"from": {req.From.UTC().Format(time.RFC3339Nano)}, "to": {req.To.UTC().Format(time.RFC3339Nano)},
	}
	if req.Source != "" {
		q.Set("source", req.Source)
	}
	if !req.AsOf.IsZero() {
		q.Set("as_of", req.AsOf.UTC().Format(time.RFC3339Nano))
	}
	if req.Strict {
		q.Set("partial", "false")
	}
	if req.AsRecorded {
		q.Set("session", sessionAsRecorded)
	}

	if req.Switch != "" {
		q.Set("switch", string(req.Switch))
	}
	if req.Adjustment != "" {
		q.Set("adjustment", string(req.Adjustment))
	}

	var out Result
	seen := map[string]bool{}
	for n := 0; ; n++ {
		if n >= maxPages {
			return Result{}, errors.New("barclient: too many pages")
		}
		base.RawQuery = q.Encode()
		body, err := c.get(ctx, &hc, base.String())
		if err != nil {
			return Result{}, err
		}
		page, cursor, err := decodePage(body)
		if err != nil {
			return Result{}, err
		}
		if err := checkPage(req, page); err != nil {
			return Result{}, err
		}
		if req.Strict && !page.Complete {
			return Result{}, &CoverageError{Qualification: page.Qualification, err: fmt.Errorf("%w: page %d", ErrIncomplete, n+1)}
		}
		if n == 0 {
			out = page
		} else if err := out.join(page); err != nil {
			return Result{}, err
		}
		if cursor == "" {
			break
		}
		if seen[cursor] {
			return Result{}, errors.New("barclient: repeated cursor")
		}
		seen[cursor] = true
		q.Set("cursor", cursor)
	}
	if len(out.Pages) > 1 {
		out.Coverage, out.Data = nil, nil
	}
	return out, nil
}

// validateRequest checks the outgoing request only; a response is validated by
// decodePage, through marketdata.Series.Validate.
func validateRequest(r Request) error {
	switch {
	case r.Instrument == "":
		return errors.New("barclient: no instrument")
	case r.Interval == "":
		return errors.New("barclient: no interval")
	case r.From.IsZero() || r.To.IsZero():
		return errors.New("barclient: from and to are required")
	case !r.To.After(r.From):
		return errors.New("barclient: to must be after from")
	}
	return nil
}

// checkPage refuses a page that does not describe the request.
func checkPage(req Request, p Result) error {
	switch {
	case !strings.EqualFold(p.Instrument, req.Instrument):
		return fmt.Errorf("%w: instrument", ErrMismatch)
	case !strings.EqualFold(p.Interval, req.Interval):
		return fmt.Errorf("%w: interval", ErrMismatch)
	case req.Source != "" && !strings.EqualFold(p.Source, req.Source):
		return fmt.Errorf("%w: source", ErrMismatch)
	case !p.From.Equal(req.From) || !p.To.Equal(req.To):
		return fmt.Errorf("%w: range", ErrMismatch)
	case !p.AsOf.Equal(req.AsOf):
		// The server must echo exactly the as_of that was asked for, and none when
		// none was. decodePage has already checked every bar against the envelope's
		// range and as_of, so with these equal the bars are checked against the request.
		return fmt.Errorf("%w: as_of", ErrMismatch)
	case req.AsRecorded != (p.Session == sessionAsRecorded):
		return fmt.Errorf("%w: session", ErrMismatch)
	}
	_, root := marketdata.FuturesRootOf(strings.ToUpper(req.Instrument))
	continuous := root && (req.Source == "" || strings.EqualFold(req.Source, sourceDatabento))
	switch c := p.Continuity; {
	case c == nil && (continuous || req.Switch != "" || req.Adjustment != ""):
		return fmt.Errorf("%w: no continuity", ErrMismatch)
	case c != nil && req.Switch != "" && c.Switch != req.Switch:
		return fmt.Errorf("%w: switch rule", ErrMismatch)
	case c != nil && req.Adjustment != "" && c.Adjustment != req.Adjustment:
		return fmt.Errorf("%w: price adjustment", ErrMismatch)
	}
	return nil
}

// join appends the next page, which must be of the same series and publication.
func (r *Result) join(p Result) error {
	if r.Version != p.Version || r.Fingerprint != p.Fingerprint || r.ArchiveFingerprint != p.ArchiveFingerprint {
		return ErrVersionChanged
	}
	if r.Source != p.Source || r.Instrument != p.Instrument || r.Interval != p.Interval ||
		!r.From.Equal(p.From) || !r.To.Equal(p.To) || !r.AsOf.Equal(p.AsOf) || r.Session != p.Session {
		return fmt.Errorf("%w: pages describe different series", ErrMismatch)
	}
	if !sameJSON(r.Pages[0].Data, p.Pages[0].Data) {
		return fmt.Errorf("%w: data differs between pages", ErrMismatch)
	}
	if !sameJSON(r.continuity, p.continuity) {
		return fmt.Errorf("%w: continuity differs between pages", ErrMismatch)
	}
	// Each page is validated on its own; only the order across the boundary is left.
	if n := len(r.Bars); n > 0 && len(p.Bars) > 0 {
		prev, next := r.Bars[n-1], p.Bars[0]
		if !next.Time.After(prev.Time) || !next.AvailableAt.After(prev.AvailableAt) {
			return fmt.Errorf("%w: page starts at %s, not after the previous page's last bar",
				marketdata.ErrInvalidSeries, next.Time.UTC().Format(time.RFC3339))
		}
	}
	r.Bars = append(r.Bars, p.Bars...)
	r.Contracts = append(r.Contracts, p.Contracts...)
	r.Adjusted = append(r.Adjusted, p.Adjusted...)
	r.Pages = append(r.Pages, p.Pages...)
	r.Complete = r.Complete && p.Complete
	r.Qualification = combine(r.Qualification, p.Qualification)
	return nil
}

// combine is the qualification of two pages: the state that takes precedence
// and, independently of it, the larger of each count. Counts are not added,
// since the windows of the pages overlap. ValidatedAt is the older of the two,
// and zero when either page has none: the range is not known to be validated
// since any time.
func combine(a, b marketdata.Qualification) marketdata.Qualification {
	switch {
	case a.ValidatedAt.IsZero() || b.ValidatedAt.IsZero():
		a.ValidatedAt = time.Time{}
	case b.ValidatedAt.Before(a.ValidatedAt):
		a.ValidatedAt = b.ValidatedAt
	}
	if b.State.Supersedes(a.State) {
		a.State = b.State
	}
	a.InvalidMonths = max(a.InvalidMonths, b.InvalidMonths)
	a.UnexplainedBars = max(a.UnexplainedBars, b.UnexplainedBars)
	a.UnknownMonths = max(a.UnknownMonths, b.UnknownMonths)
	a.KnownHoleBars = max(a.KnownHoleBars, b.KnownHoleBars)
	return a
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(orNull(a), &x) == nil && json.Unmarshal(orNull(b), &y) == nil && reflect.DeepEqual(x, y)
}

func orNull(b json.RawMessage) []byte {
	if len(b) == 0 {
		return []byte("null")
	}
	return b
}

var safeCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// refusedForData reports whether an error response refuses the range because of its
// data, and the sentinel it is classified as; nil for one that has none.
func refusedForData(status int, code string) (sentinel error, ok bool) {
	switch {
	case status == http.StatusUnprocessableEntity && code == "incomplete":
		return ErrIncomplete, true // a strict refusal
	case status == http.StatusNotFound && code == "no_data":
		return ErrNoData, true // not an incomplete read, and not an unknown endpoint
	case status == http.StatusUnprocessableEntity && code == "mixed_series":
		return nil, true
	}
	return nil, false
}

// refusal reads an error response: error.code if it is a short plain token, else
// "", and coverage.qualification, whose State is unknown when the body has none
// this client understands. It streams the body (at most maxErrBody bytes) and
// stops as soon as both are read, or at the code when it is not a refusal for the
// data (refusedForData), so another error never waits for the rest of its body. The server writes them before the lists of
// months and gaps, so a refusal that carries a large coverage block is still
// classified. The message is never read into the result.
func refusal(status int, body io.Reader) (code string, q marketdata.Qualification) {
	q.State = marketdata.CoverageUnknown
	dec := json.NewDecoder(io.LimitReader(body, maxErrBody))
	// find calls visit with each key of the object that comes next; visit reads the
	// key's value and reports whether to go on. It reports whether the object was
	// read to its end.
	find := func(visit func(key string) bool) bool {
		if t, err := dec.Token(); err != nil || t != json.Delim('{') {
			return false
		}
		for dec.More() {
			t, err := dec.Token()
			key, _ := t.(string)
			if err != nil || !visit(key) {
				return false
			}
		}
		_, err := dec.Token()
		return err == nil
	}
	skip := func() bool {
		var v json.RawMessage
		return dec.Decode(&v) == nil
	}
	find(func(key string) bool {
		switch key {
		case "error":
			return find(func(key string) bool {
				if key != "code" {
					return skip()
				}
				var c string
				if dec.Decode(&c) != nil || !safeCode.MatchString(c) {
					return false
				}
				code = c
				_, forData := refusedForData(status, code)
				return forData
			})
		case "coverage":
			return find(func(key string) bool {
				if key != "qualification" {
					return skip()
				}
				var raw json.RawMessage
				if dec.Decode(&raw) != nil {
					return false
				}
				var got marketdata.Qualification
				if json.Unmarshal(raw, &got) == nil && got.State.Valid() {
					q = got
				}
				return code == "" // with the code read, nothing after it is needed
			})
		}
		return skip()
	})
	return code, q
}

// get returns the body of a 200 response. Errors name the status and, only if it
// is a short plain token, the server's error code: never the server's message,
// the URL's credentials or the token.
func (c Client) get(ctx context.Context, hc *http.Client, u string) ([]byte, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, errors.New("barclient: bad request")
	}
	r.Header.Set("Accept", "application/json")
	if c.Token != "" {
		r.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := hc.Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("barclient: %w", ctx.Err())
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL
		}
		return nil, fmt.Errorf("barclient: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		code, q := refusal(resp.StatusCode, resp.Body)
		if code == "" {
			return nil, fmt.Errorf("barclient: server returned status %d", resp.StatusCode)
		}
		err := fmt.Errorf("barclient: server returned status %d (%s)", resp.StatusCode, code)
		sentinel, forData := refusedForData(resp.StatusCode, code)
		if sentinel != nil { // classifiable, status and code kept
			err = fmt.Errorf("%w: %w", err, sentinel)
		}
		if forData {
			err = &CoverageError{Qualification: q, err: err}
		}
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("barclient: read response: %w", err)
	}
	if len(b) > maxBody {
		return nil, errors.New("barclient: response too large")
	}
	return bytes.TrimSpace(b), nil
}
