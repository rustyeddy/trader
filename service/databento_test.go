package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/provider/databento"
)

type fixedDatabentoKey string

func (k fixedDatabentoKey) Key(context.Context) (string, error) { return string(k), nil }

// fakeDatabento answers quotes with cost and data requests with one bar, one
// definition or no status messages, and counts both.
type fakeDatabento struct {
	url           string
	cost          string
	costs         int
	fetched       []string // "<schema> <start> <end>"
	currency      string
	volume        int
	status        int
	warning       string
	malformedBars bool
	echoKey       bool // the bars name the key and its encoding as their symbol
}

func newFakeDatabento(t *testing.T) *fakeDatabento {
	t.Helper()
	f := &fakeDatabento{cost: "0.10", currency: "USD", volume: 100, status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v0/metadata.get_cost" {
			f.costs++
			_, _ = io.WriteString(w, f.cost)
			return
		}
		assert.NoError(t, r.ParseForm())
		form := r.PostForm
		f.fetched = append(f.fetched, form.Get("schema")+" "+form.Get("start")+" "+form.Get("end"))
		if f.warning != "" {
			w.Header().Set("X-Warning", f.warning)
		}
		w.WriteHeader(f.status)
		switch form.Get("schema") {
		case "definition":
			_, _ = fmt.Fprintf(w, "raw_symbol,min_price_increment,unit_of_measure_qty,currency,expiration,symbol\n"+
				"ESH4,0.250000000,50.000000000,%s,2024-03-15T13:30:00.000000000Z,ESH4\n", f.currency)
		case "ohlcv-1h":
			if f.malformedBars {
				_, _ = io.WriteString(w, "surprise\n")
				return
			}
			symbol := "ESH4"
			if f.echoKey {
				key, _, _ := r.BasicAuth()
				symbol = key + " " + r.Header.Get("Authorization")
			}
			_, _ = fmt.Fprintf(w, "ts_event,open,high,low,close,volume,symbol\n"+
				"2023-11-30T23:00:00.000000000Z,4580,4585,4579,4584,%d,%s\n", f.volume, symbol)
		case "status":
			_, _ = io.WriteString(w, "ts_event,action,reason,trading_event,symbol\n")
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

var databentoNow = time.Date(2024, 4, 1, 12, 0, 0, 0, time.UTC)

const databentoBarsPath = "databento/raw/ESH2024/2023/11/ESH2024-2023-11-h1.csv"

func esRequest() DatabentoRequest {
	return DatabentoRequest{Instrument: "ESH2024", MaxCost: "1", Now: databentoNow}
}

func (f *fakeDatabento) download(req DatabentoRequest) ([]DatabentoEvent, error) {
	var events []DatabentoEvent
	err := DownloadDatabento(context.Background(), nil, DatabentoConfig{BaseURL: f.url, Credential: fixedDatabentoKey("k-secret")}, req,
		func(e DatabentoEvent) { events = append(events, e) })
	return events, err
}

func eventKinds(events []DatabentoEvent) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Kind)
	}
	return out
}

func storedFiles(t *testing.T) []string {
	t.Helper()
	files, err := store.List("")
	require.NoError(t, err)
	return files
}

func TestDownloadDatabento_QuoteOnlyBuysAndWritesNothing(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	req := esRequest()
	req.QuoteOnly, req.MaxCost = true, ""

	events, err := f.download(req)

	require.NoError(t, err)
	assert.Equal(t, 2, f.costs)
	assert.Empty(t, f.fetched)
	assert.Empty(t, storedFiles(t))
	assert.Equal(t, []string{"quote", "quote", "total"}, eventKinds(events))
	assert.Equal(t, "0.2", events[2].Cost)
}

func TestDownloadDatabento_NothingIsBoughtWithoutAnAdequateMaximum(t *testing.T) {
	for name, tc := range map[string]struct {
		max  string
		want error
	}{"none": {"", ErrNoMaxCost}, "too low": {"0.1999999999999999999", ErrOverMaxCost}} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			f := newFakeDatabento(t)
			req := esRequest()
			req.MaxCost = tc.max

			_, err := f.download(req)

			require.ErrorIs(t, err, tc.want)
			assert.ErrorContains(t, err, "0.2")
			assert.Empty(t, f.fetched)
			assert.Empty(t, storedFiles(t))
		})
	}
	t.Run("exactly the total", func(t *testing.T) {
		storetest.Root(t)
		f := newFakeDatabento(t)
		req := esRequest()
		req.MaxCost = "0.2"

		_, err := f.download(req)

		require.NoError(t, err)
		assert.Len(t, f.fetched, 2)
	})
}

func TestDownloadDatabento_RefusesABadRequestBeforeAsking(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	day := func(m time.Month, d int) time.Time { return time.Date(2024, m, d, 0, 0, 0, 0, time.UTC) }
	for name, change := range map[string]func(*DatabentoRequest){
		"instrument":          func(r *DatabentoRequest) { r.Instrument = "ESH4" },
		"no time":             func(r *DatabentoRequest) { r.Now = time.Time{} },
		"maximum":             func(r *DatabentoRequest) { r.MaxCost = "1e3" },
		"negative maximum":    func(r *DatabentoRequest) { r.MaxCost = "-1" },
		"not yet":             func(r *DatabentoRequest) { r.Now = time.Date(2023, 11, 30, 23, 0, 0, 0, time.UTC) },
		"half a status range": func(r *DatabentoRequest) { r.StatusFrom = day(1, 1) },
		"empty status range":  func(r *DatabentoRequest) { r.StatusFrom, r.StatusTo = day(1, 2), day(1, 2) },
		"status hours":        func(r *DatabentoRequest) { r.StatusFrom, r.StatusTo = day(1, 2).Add(time.Hour), day(1, 3) },
		"status to tomorrow":  func(r *DatabentoRequest) { r.Now, r.StatusFrom, r.StatusTo = day(3, 5), day(3, 1), day(3, 6) },
	} {
		req := esRequest()
		change(&req)

		_, err := f.download(req)

		assert.Error(t, err, name)
	}
	assert.Zero(t, f.costs)
	assert.Empty(t, f.fetched)
	assert.Error(t, DownloadDatabento(context.Background(), nil, DatabentoConfig{}, esRequest(), nil))
}

func TestDownloadDatabento_BuysOnceAndRebuildsDeletedFilesFree(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)

	events, err := f.download(esRequest())
	require.NoError(t, err)
	assert.Equal(t, []string{"quote", "quote", "total", "response", "file", "response", "file"}, eventKinds(events))
	assert.Equal(t, []string{"definition 2023-11-30T00:00:00Z 2024-03-16T00:00:00Z", "ohlcv-1h 2023-11-30T22:00:00Z 2024-03-16T00:00:00Z"}, f.fetched)
	first, err := store.Read(databentoBarsPath)
	require.NoError(t, err)
	require.NoError(t, store.Remove(context.Background(), "databento/raw"))

	req := esRequest()
	req.MaxCost = "" // nothing is bought
	events, err = f.download(req)

	require.NoError(t, err)
	assert.Equal(t, []string{"held", "held", "total", "response", "file", "response", "file"}, eventKinds(events))
	assert.Len(t, f.fetched, 2)
	assert.Equal(t, 2, f.costs)
	again, err := store.Read(databentoBarsPath)
	require.NoError(t, err)
	assert.Equal(t, first, again)
}

func TestDownloadDatabento_ForceBuysAgainAndArchivesWhatItReplaces(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	_, err := f.download(esRequest())
	require.NoError(t, err)
	old, err := store.Read(databentoBarsPath)
	require.NoError(t, err)
	f.volume = 101
	req := esRequest()
	req.Force, req.Now = true, databentoNow.Add(time.Hour)

	_, err = f.download(req)

	require.NoError(t, err)
	assert.Len(t, f.fetched, 4)
	snapshots, err := store.List("databento/snapshots/ESH2024")
	require.NoError(t, err)
	require.Len(t, snapshots, 2, "the definition and the bars")
	var archived []string
	for _, s := range snapshots {
		data, err := store.Read(s)
		require.NoError(t, err)
		archived = append(archived, string(data))
	}
	assert.Contains(t, archived, string(old))
}

func TestDownloadDatabento_ADefinitionThatDisagreesNeverBuysTheBars(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	f.currency = "EUR"

	for range 2 {
		_, err := f.download(esRequest())

		require.ErrorIs(t, err, databento.ErrDefinitionMismatch)
		assert.ErrorContains(t, err, "--force", "bought or held, the message says how to buy it again")
	}

	require.Len(t, f.fetched, 1)
	assert.Contains(t, f.fetched[0], "definition")
	responses, err := store.List("databento/responses")
	require.NoError(t, err)
	assert.Len(t, responses, 2, "the paid response stays")
	_, err = store.List("databento/raw")
	assert.Error(t, err, "no raw file")
}

func TestDownloadDatabento_ALiveContractIsClippedAndBoughtAgainLater(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	req := esRequest()
	req.Now = time.Date(2024, 1, 10, 15, 0, 0, 0, time.UTC)
	_, err := f.download(req)
	require.NoError(t, err)
	_, err = f.download(req)
	require.NoError(t, err)
	require.Len(t, f.fetched, 2)

	req.Now = req.Now.AddDate(0, 0, 1)
	_, err = f.download(req)

	require.NoError(t, err)
	assert.Equal(t, []string{
		"definition 2023-11-30T00:00:00Z 2024-01-10T00:00:00Z", "ohlcv-1h 2023-11-30T22:00:00Z 2024-01-10T00:00:00Z",
		"definition 2023-11-30T00:00:00Z 2024-01-11T00:00:00Z", "ohlcv-1h 2023-11-30T22:00:00Z 2024-01-11T00:00:00Z",
	}, f.fetched)
}

func TestDownloadDatabento_Status(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	status := func(from, to int) DatabentoRequest {
		req := esRequest()
		req.StatusFrom = time.Date(2024, 1, from, 0, 0, 0, 0, time.UTC)
		req.StatusTo = time.Date(2024, 1, to, 0, 0, 0, 0, time.UTC)
		return req
	}
	_, err := f.download(status(5, 10))
	require.NoError(t, err)
	assert.Equal(t, []string{"status 2024-01-05T00:00:00Z 2024-01-10T00:00:00Z"}, f.fetched)

	_, err = f.download(status(6, 8))
	require.NoError(t, err, "a covered range is held")
	for _, r := range []DatabentoRequest{status(8, 12), status(1, 20)} {
		_, err = f.download(r)
		assert.ErrorContains(t, err, "from 2024-01-05 to 2024-01-10")
	}
	assert.Len(t, f.fetched, 1)
	assert.Equal(t, 1, f.costs)

	_, err = f.download(status(10, 12))
	require.NoError(t, err)
	assert.Len(t, f.fetched, 2)
}

func TestDownloadDatabento_AMalformedResponseIsKeptAndNotBoughtAgain(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	f.malformedBars = true

	for range 2 {
		_, err := f.download(esRequest())

		require.ErrorIs(t, err, databento.ErrMalformedData)
		assert.ErrorContains(t, err, "--force")
	}

	assert.Len(t, f.fetched, 2)
}

func TestDownloadDatabento_AResponseThatHoldsTheKeyIsNeitherKeptNorShown(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	f.echoKey = true
	encoded := base64.StdEncoding.EncodeToString([]byte("k-secret:"))

	_, err := f.download(esRequest())

	require.ErrorIs(t, err, databento.ErrResponse)
	assert.NotContains(t, err.Error(), "k-secret")
	assert.NotContains(t, err.Error(), encoded)
	files := storedFiles(t)
	require.NotEmpty(t, files, "the definition was bought first")
	for _, name := range files {
		data, err := store.Read(name)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "k-secret", name)
		assert.NotContains(t, string(data), encoded, name)
	}
}

// Databento's ESH4 is March 2014 and March 2024: dates outside the contract's own
// range would store another contract's messages under this one's name.
func TestDownloadDatabento_StatusOutsideTheContractsRangeIsRefused(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	status := func(from, to string) DatabentoRequest {
		req := esRequest()
		var err error
		req.StatusFrom, err = time.Parse(time.DateOnly, from)
		require.NoError(t, err)
		req.StatusTo, err = time.Parse(time.DateOnly, to)
		require.NoError(t, err)
		return req
	}

	for _, r := range [][2]string{
		{"2014-01-06", "2014-01-10"}, // ESH2014's
		{"2023-11-29", "2023-12-05"},
		{"2024-03-10", "2024-03-17"},
	} {
		_, err := f.download(status(r[0], r[1]))
		assert.ErrorContains(t, err, "is not inside that of ESH2024, 2023-11-30 to 2024-03-16", r)
	}
	assert.Zero(t, f.costs)
	assert.Empty(t, f.fetched)
	assert.Empty(t, storedFiles(t))

	_, err := f.download(status("2023-11-30", "2024-03-16"))
	require.NoError(t, err, "the whole range")
	assert.Equal(t, []string{"status 2023-11-30T00:00:00Z 2024-03-16T00:00:00Z"}, f.fetched)
}

// cancelAfterFetch cancels the run as soon as the bars have arrived.
type cancelAfterFetch struct {
	DatabentoFetcher
	cancel context.CancelFunc
}

func (c cancelAfterFetch) Fetch(ctx context.Context, req databento.Request) (databento.Response, error) {
	resp, err := c.DatabentoFetcher.Fetch(ctx, req)
	if req.Schema == databento.SchemaBars {
		c.cancel()
	}
	return resp, err
}

func TestDownloadDatabento_ACancelAfterTheResponseArrivedLosesNothing(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	client, err := databento.NewClient(databento.ClientConfig{BaseURL: f.url, Credential: fixedDatabentoKey("k-secret")})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err = DownloadDatabentoFrom(ctx, nil, cancelAfterFetch{client, cancel}, esRequest(), nil)

	require.ErrorIs(t, err, context.Canceled)
	_, err = store.Read(databentoBarsPath)
	require.Error(t, err)
	_, err = f.download(esRequest())
	require.NoError(t, err)
	assert.Len(t, f.fetched, 2, "the next run buys nothing")
	_, err = store.Read(databentoBarsPath)
	assert.NoError(t, err)
}

func TestDownloadDatabento_WarningsAndAPartialResultAreReportedAndRecorded(t *testing.T) {
	storetest.Root(t)
	f := newFakeDatabento(t)
	f.status, f.warning = http.StatusPartialContent, `["2024-01-02 is degraded"]`

	for range 2 {
		events, err := f.download(esRequest())
		require.NoError(t, err)

		var got []string
		for _, e := range events {
			if e.Kind == DatabentoWarning {
				got = append(got, e.Schema+": "+e.Warning)
			}
		}
		require.Len(t, got, 4)
		assert.Contains(t, got[0], "definition: http 206")
		assert.Equal(t, "definition: 2024-01-02 is degraded", got[1])
	}
	assert.Len(t, f.fetched, 2)
	files, err := store.List("databento/responses/ESH2024")
	require.NoError(t, err)
	records := 0
	for _, name := range files {
		if strings.HasSuffix(name, ".json") {
			data, err := store.Read(name)
			require.NoError(t, err)
			assert.Contains(t, string(data), `"http_status":206,"warnings":["2024-01-02 is degraded"]`)
			assert.NotContains(t, string(data), "k-secret")
			records++
		}
	}
	assert.Equal(t, 2, records)
}
