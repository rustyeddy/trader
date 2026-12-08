package service

import (
	"bytes"
	"context"
	"io/fs"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

// retireMonths rewrites the months of the current version of a series under a
// calendar the codec no longer reads, as a calendar upgrade leaves them.
func retireMonths(t *testing.T, source string, months ...time.Time) {
	t.Helper()
	for _, m := range months {
		path := currentPath(t, source, "SPY", m)
		data, err := store.Read(path)
		require.NoError(t, err)
		old := bytes.ReplaceAll(data, []byte("us-equity-calendar-v3"), []byte("us-equity-calendar-v2"))
		require.NotEqual(t, data, old)
		require.NoError(t, store.Write(context.Background(), path, old))
	}
}

// TestRebuildSeries_RepublishesEachSourceFromItsArchivedInput: after an upgrade
// leaves the published months unreadable, a rebuild from the archived input the
// series records publishes a new version of it, keeping the previous one, for
// Stooq and for Alpaca.
func TestRebuildSeries_RepublishesEachSourceFromItsArchivedInput(t *testing.T) {
	for _, source := range []string{SourceStooq, SourceAlpaca} {
		t.Run(source, func(t *testing.T) {
			storetest.Root(t)
			ctx := context.Background()
			var fingerprint, before, month string
			from, to := utc(2024, 11, 1, 0), utc(2024, 12, 1, 0)
			if source == SourceStooq {
				fingerprint = buildSPY(t, stooqRow("20240328", "10"), stooqRow("20240401", "20"))
				from, to = utc(2024, 3, 1, 0), utc(2024, 5, 1, 0)
				retireMonths(t, source, utc(2024, 3, 1, 0), utc(2024, 4, 1, 0))
			} else {
				built, err := refreshAlpaca(t, &fakeDaily{bars: novemberBars("600")}, utc(2024, 12, 1, 12))
				require.NoError(t, err)
				fingerprint = built.Fingerprint
				retireMonths(t, source, from)
			}
			month = currentPath(t, source, "SPY", from)
			before = month[:len(month)-len("/2024/03/SPY-2024-03-d1.csv")]
			_, err := Status(ctx, nil, LoadRequest{Source: source, Instruments: []string{"SPY"}, Interval: "d1", From: from, To: to})
			require.Error(t, err, "the upgrade made the series stale")

			got, err := RebuildSeries(ctx, nil, RebuildRequest{Source: source, Instrument: "SPY", Snapshot: fingerprint, BuiltAt: utc(2026, 12, 7, 18)}, nil)

			require.NoError(t, err)
			assert.Equal(t, fingerprint, got.Fingerprint)
			assert.NotEmpty(t, got.PreviousVersion)
			assert.Contains(t, before, got.PreviousVersion, "it replaced the version that was current")
			assert.NotEqual(t, got.Version, got.PreviousVersion)
			status, err := Status(ctx, nil, LoadRequest{Source: source, Instruments: []string{"SPY"}, Interval: "d1", From: from, To: to})
			require.NoError(t, err)
			assert.Equal(t, got.Version, status.Instruments[0].Data.Version)
			kept, err := store.Read(month)
			require.NoError(t, err, "the previous version is kept")
			assert.Contains(t, string(kept), "us-equity-calendar-v2", "as it was")
		})
	}
}

func TestRebuildSeries_Refusals(t *testing.T) {
	storetest.Root(t)
	ctx := context.Background()
	fingerprint := buildSPY(t, stooqRow("20240328", "10"), stooqRow("20240401", "20"))
	version := func() string { return currentPath(t, SourceStooq, "SPY", utc(2024, 3, 1, 0)) }
	before := version()
	for want, req := range map[string]RebuildRequest{
		`source "oanda"`:             {Source: "oanda", Instrument: "SPY", Snapshot: fingerprint},
		`stooq has only QQQ and SPY`: {Source: SourceStooq, Instrument: "IWM", Snapshot: fingerprint},
		"no snapshot":                {Source: SourceStooq, Instrument: "SPY"},
		"not 64 lower-case hex":      {Source: SourceStooq, Instrument: "SPY", Snapshot: "sha256:abc"},
		"snapshot: open":             {Source: SourceStooq, Instrument: "SPY", Snapshot: "sha256:" + string(bytes.Repeat([]byte("0"), 64))},
	} {
		_, err := RebuildSeries(ctx, nil, req, nil)
		require.Error(t, err, want)
		assert.ErrorContains(t, err, want)
	}
	_, err := RebuildSeries(ctx, nil, RebuildRequest{Source: SourceStooq, Instrument: "SPY", Snapshot: "sha256:" + string(bytes.Repeat([]byte("0"), 64))}, nil)
	assert.ErrorIs(t, err, fs.ErrNotExist, "a snapshot never archived")
	assert.Equal(t, before, version(), "no refusal moved the pointer")

	again, err := RebuildSeries(ctx, nil, RebuildRequest{Source: SourceStooq, Instrument: "SPY", Snapshot: fingerprint}, nil)
	require.NoError(t, err)
	assert.Equal(t, again.PreviousVersion, again.Version, "a series that is already this build is left as it is")
}
