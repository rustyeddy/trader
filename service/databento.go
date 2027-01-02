package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/rustyeddy/trader/marketdata"
	"github.com/rustyeddy/trader/provider/databento"
)

var (
	// ErrNoMaxCost reports a purchase asked for without a maximum cost.
	ErrNoMaxCost = errors.New("download: no maximum cost")
	// ErrOverMaxCost reports a quoted cost above the maximum.
	ErrOverMaxCost = errors.New("download: the quoted cost is above the maximum")
)

// DatabentoCredential supplies Databento's API key for each request. The
// transport implements it over the environment, so the service and the client
// never hold the key.
type DatabentoCredential interface {
	Key(ctx context.Context) (string, error)
}

// DatabentoConfig is what the transport decides about reaching Databento.
type DatabentoConfig struct {
	// BaseURL is Databento's historical API host; empty means
	// databento.DefaultBaseURL.
	BaseURL string
	// Credential supplies the key. Required.
	Credential DatabentoCredential
}

// DatabentoRequest asks for one futures contract's data.
type DatabentoRequest struct {
	// Instrument is the contract, such as ESH2024.
	Instrument string
	// StatusFrom and StatusTo, both midnight UTC and StatusTo exclusive, ask for
	// the market status messages of that range instead of the definition and the
	// hourly bars. The range must lie inside the contract's own
	// (databento.SchemaRange).
	StatusFrom, StatusTo time.Time
	// MaxCost is the most to spend, in US dollars, such as "2.50". There is no
	// default.
	MaxCost string
	// QuoteOnly asks for the price and buys nothing.
	QuoteOnly bool
	// Force buys again what is already stored.
	Force bool
	// Now is the retrieval time. A live contract is downloaded up to its UTC day.
	Now time.Time
}

// The kinds of DatabentoEvent.
const (
	// DatabentoQuote is the price of an item that would be bought.
	DatabentoQuote = "quote"
	// DatabentoHeld is an item a stored response already covers.
	DatabentoHeld = "held"
	// DatabentoTotal is the price of everything that would be bought.
	DatabentoTotal = "total"
	// DatabentoResponse is the stored response an item's files are written from.
	DatabentoResponse = "response"
	// DatabentoWarning is Databento's warning about a response.
	DatabentoWarning = "warning"
	// DatabentoFile is one raw file.
	DatabentoFile = "file"
)

// DatabentoEvent is one step of a download, in the order the steps happen.
type DatabentoEvent struct {
	Kind string
	// Schema and [Start, End) say which item.
	Schema     string
	Start, End time.Time
	// Cost is in US dollars (quote and total).
	Cost string
	// SHA256 names the stored response (held and response).
	SHA256 string
	// Warning is the text of a warning.
	Warning string
	// Path, Rows and Action are a raw file's: "added", "changed" or "same". Path is
	// relative to the data root.
	Path   string
	Rows   int
	Action string
	// Bad counts the rows of a file kept although wrong in themselves (file).
	Bad int
}

// DatabentoFetcher is what DownloadDatabentoFrom needs from Databento's client.
type DatabentoFetcher interface {
	Cost(ctx context.Context, req databento.Request) (string, error)
	Fetch(ctx context.Context, req databento.Request) (databento.Response, error)
}

// DownloadDatabento is DownloadDatabentoFrom over the client cfg describes.
func DownloadDatabento(ctx context.Context, log *slog.Logger, cfg DatabentoConfig, req DatabentoRequest, report func(DatabentoEvent)) error {
	if cfg.Credential == nil {
		return errors.New("download: no credential")
	}
	base := cfg.BaseURL
	if base == "" {
		base = databento.DefaultBaseURL
	}
	client, err := databento.NewClient(databento.ClientConfig{BaseURL: base, Credential: cfg.Credential})
	if err != nil {
		return err
	}
	return DownloadDatabentoFrom(ctx, log, client, req, report)
}

var maxCostText = regexp.MustCompile(`^\d+(\.\d+)?$`)

// databentoItem is one response a download needs.
type databentoItem struct {
	request databento.Request
	held    bool
	stored  databento.Stored
	quote   string
}

func (i databentoItem) event(kind string) DatabentoEvent {
	return DatabentoEvent{Kind: kind, Schema: i.request.Schema, Start: i.request.Start, End: i.request.End}
}

// DownloadDatabentoFrom gets one contract's definition and hourly bars, or its
// status messages, into the raw files (ADR-103). What a stored response covers is
// not bought again; the rest is quoted first, and bought only when the total is
// within req.MaxCost. A response received whole is saved before it is read, and a
// later run that it covers uses it at no cost. One cut off while it arrives is
// not saved, and Databento may bill the part it sent. report (may be nil)
// gets each step. log may be nil.
func DownloadDatabentoFrom(ctx context.Context, log *slog.Logger, f DatabentoFetcher, req DatabentoRequest, report func(DatabentoEvent)) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if report == nil {
		report = func(DatabentoEvent) {}
	}
	var limit *big.Rat
	if req.MaxCost != "" {
		var ok bool
		if !maxCostText.MatchString(req.MaxCost) {
			return fmt.Errorf("download: maximum cost %q is not a number of US dollars, such as 2.50", req.MaxCost)
		}
		if limit, ok = new(big.Rat).SetString(req.MaxCost); !ok {
			return fmt.Errorf("download: maximum cost %q is not a number of US dollars, such as 2.50", req.MaxCost)
		}
	}
	items, err := databentoItems(req)
	if err != nil {
		return err
	}
	contract := items[0].request.Contract

	if !req.Force {
		for i := range items {
			it := &items[i]
			r := it.request
			it.stored, it.held, err = databento.FindResponse(contract, r.Schema, r.Start, r.End)
			if err != nil {
				return fmt.Errorf("download: %w", err)
			}
			if it.held || r.Schema != databento.SchemaStatus {
				continue
			}
			old, overlaps, err := databento.FindOverlap(contract, r.Schema, r.Start, r.End)
			if err != nil {
				return fmt.Errorf("download: %w", err)
			}
			if overlaps {
				return fmt.Errorf("download: status of %s from %s to %s is already stored, which only partly overlaps the range asked for: ask for a range outside or inside it, or --force to buy again",
					contract.Symbol(), old.Start.Format(time.DateOnly), old.End.Format(time.DateOnly))
			}
		}
	}

	total := new(big.Rat)
	buy := false
	for i := range items {
		it := &items[i]
		if it.held {
			e := it.event(DatabentoHeld)
			e.SHA256 = it.stored.Record.SHA256
			report(e)
			continue
		}
		if it.quote, err = f.Cost(ctx, it.request); err != nil {
			return fmt.Errorf("download: %w", err)
		}
		cost, ok := new(big.Rat).SetString(it.quote)
		if !ok || cost.Sign() < 0 {
			return fmt.Errorf("download: quoted cost %q is not a non-negative number", it.quote)
		}
		total.Add(total, cost)
		buy = true
		e := it.event(DatabentoQuote)
		e.Cost = it.quote
		report(e)
	}
	totalText := decimalText(total)
	report(DatabentoEvent{Kind: DatabentoTotal, Cost: totalText})
	if req.QuoteOnly {
		return nil
	}
	if buy {
		if limit == nil {
			return fmt.Errorf("%w: the quoted total is USD %s", ErrNoMaxCost, totalText)
		}
		if total.Cmp(limit) > 0 {
			return fmt.Errorf("%w: total USD %s, maximum USD %s", ErrOverMaxCost, totalText, req.MaxCost)
		}
	}

	for _, it := range items {
		if err := downloadDatabentoItem(ctx, log, f, it, req.Now, report); err != nil {
			return err
		}
	}
	return nil
}

// downloadDatabentoItem buys one item unless it is held, and writes its raw
// files.
func downloadDatabentoItem(ctx context.Context, log *slog.Logger, f DatabentoFetcher, it databentoItem, now time.Time, report func(DatabentoEvent)) error {
	stored := it.stored
	if !it.held {
		resp, err := f.Fetch(ctx, it.request)
		if err != nil {
			return fmt.Errorf("download: %w", err)
		}
		record, err := databento.SaveResponse(ctx, it.request, it.quote, now, resp)
		if err != nil {
			return fmt.Errorf("download: %w", err)
		}
		stored = databento.Stored{Record: record, Body: resp.Body}
	}
	e := it.event(DatabentoResponse)
	e.SHA256 = stored.Record.SHA256
	report(e)
	warnings := stored.Record.Warnings
	if stored.Record.Status == 206 {
		warnings = append([]string{"http 206: Databento resolved the symbols only partly"}, warnings...)
	}
	for _, w := range warnings {
		log.Warn("databento warning", "schema", it.request.Schema, "warning", w)
		e := it.event(DatabentoWarning)
		e.Warning = w
		report(e)
	}
	files, err := databento.WriteRaw(ctx, stored.Record, stored.Body)
	for _, file := range files {
		log.Info("raw file", "path", file.Path, "action", string(file.Action), "rows", file.Rows, "bad", file.Bad)
		e := it.event(DatabentoFile)
		e.Path, e.Rows, e.Action, e.Bad = file.Path, file.Rows, string(file.Action), file.Bad
		report(e)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, databento.ErrMalformedData), errors.Is(err, databento.ErrDefinitionMismatch):
		return fmt.Errorf("download: the stored %s response %s cannot be used (--force buys it again): %w", it.request.Schema, stored.Record.SHA256, err)
	}
	return fmt.Errorf("download: %w", err)
}

// databentoItems is what the request needs, in the order it is bought: the
// definition before the bars, so a definition that disagrees stops the run before
// the bars are paid for.
func databentoItems(req DatabentoRequest) ([]databentoItem, error) {
	contract, err := marketdata.ParseFuturesContract(strings.TrimSpace(req.Instrument))
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	if req.Now.IsZero() {
		return nil, errors.New("download: no retrieval time")
	}
	today := req.Now.UTC().Truncate(24 * time.Hour)
	item := func(schema string, start, end time.Time) databentoItem {
		return databentoItem{request: databento.Request{Contract: contract, Schema: schema, Start: start, End: end}}
	}
	if !req.StatusFrom.IsZero() || !req.StatusTo.IsZero() {
		from, to := req.StatusFrom.UTC(), req.StatusTo.UTC()
		switch {
		case req.StatusFrom.IsZero() || req.StatusTo.IsZero():
			return nil, errors.New("download: a status download needs both ends of its range")
		case !from.Equal(from.Truncate(24*time.Hour)) || !to.Equal(to.Truncate(24*time.Hour)):
			return nil, errors.New("download: a status range is whole UTC days")
		case !to.After(from):
			return nil, errors.New("download: the end of the status range must be after its start")
		case to.After(today):
			return nil, fmt.Errorf("download: the status range ends %s, which must not be after today, %s UTC (the end is not included)", to.Format(time.DateOnly), today.Format(time.DateOnly))
		}
		// Databento's symbol repeats every ten years (ESH4 is March 2014 and March
		// 2024), and only the dates say which contract is meant.
		if start, end := databento.SchemaRange(contract, databento.SchemaStatus); from.Before(start) || to.After(end) {
			return nil, fmt.Errorf("download: the status range %s to %s is not inside that of %s, %s to %s", from.Format(time.DateOnly), to.Format(time.DateOnly),
				contract.Symbol(), start.Format(time.DateOnly), end.Format(time.DateOnly))
		}
		return []databentoItem{item(databento.SchemaStatus, from, to)}, nil
	}
	var out []databentoItem
	for _, schema := range []string{databento.SchemaDefinition, databento.SchemaBars} {
		start, end := databento.SchemaRange(contract, schema)
		if end.After(today) {
			end = today // a live contract
		}
		if !end.After(start) {
			return nil, fmt.Errorf("download: %s: nothing to download yet: its data starts %s", contract.Symbol(), start.Format(time.RFC3339))
		}
		out = append(out, item(schema, start, end))
	}
	return out, nil
}

// decimalText writes a sum of decimal numbers exactly.
func decimalText(r *big.Rat) string {
	places, _ := r.FloatPrec()
	return r.FloatString(places)
}
