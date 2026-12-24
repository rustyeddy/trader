//go:build unix

package service

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/rustyeddy/trader/internal/store/storetest"
	"github.com/rustyeddy/trader/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Reads do not so much as open a raw file: here it is a named pipe, which holds
// whoever opens it for reading until a writer comes. That goes for a month whose
// canonical file is malformed too, whose evidence is of the bytes the load read.
func TestReads_DoNotOpenARawFile(t *testing.T) {
	for name, canonical := range map[string]string{"a sound month": "", "a malformed canonical file": "junk\n"} {
		t.Run(name, func(t *testing.T) {
			storetest.Root(t)
			threeHours(t)
			if canonical != "" {
				require.NoError(t, os.WriteFile(monthPath(t, "canonical", "EURUSD"), []byte(canonical), 0o600))
				_, err := swept(t, SweepRequest{})
				require.ErrorIs(t, err, ErrVerifyFailed)
			}
			raw := monthPath(t, "raw", "EURUSD")
			require.NoError(t, os.Remove(raw))
			require.NoError(t, syscall.Mkfifo(raw, 0o600))

			done := make(chan ManifestDataset, 1)
			go func() {
				// Not Audit: its own raw list reads raw by design.
				qualificationOf(t, barsReq(utc(2024, 1, 9, 0), utc(2024, 1, 9, 3)))
				done <- datasetOf(t, manifestAt(t, manifestNow), "oanda", "EURUSD", "h1")
			}()

			select {
			case d := <-done:
				require.NotNil(t, d.Qualification)
				if canonical != "" {
					assert.Equal(t, marketdata.CoverageInvalid, d.Qualification.State)
				}
			case <-time.After(10 * time.Second):
				w, err := os.OpenFile(raw, os.O_WRONLY|syscall.O_NONBLOCK, 0) // release the reader
				if err == nil {
					require.NoError(t, w.Close())
				}
				t.Fatal("a read opened the raw file")
			}
		})
	}
}
