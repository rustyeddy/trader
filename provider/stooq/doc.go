// Package stooq reads Stooq's daily US data: the member of a bulk archive
// (d_us_txt.zip), the same bytes extracted from it, or a symbol's single-symbol
// download. It parses and maps only, into the marketdata.SourcePartition the
// market-data service converts to canonical bars (ADR-095); it rejects nothing
// for market reasons, sets no opening or availability time and writes nothing.
//
// The format is a header line and one row per day:
//
//	<TICKER>,<PER>,<DATE>,<TIME>,<OPEN>,<HIGH>,<LOW>,<CLOSE>,<VOL>,<OPENINT>
//	SPY.US,D,20050225,000000,92.7949,93.8716,92.7097,93.6948,79289004,0
//
// Parse also reads the single-symbol download, which has no ticker, period or
// open interest columns:
//
//	Date,Open,High,Low,Close,Volume
//	2005-02-25,92.7949,93.8716,92.7097,93.6948,79289004
//
// Files are read from the data root through the store. Client fetches that
// download, one request per symbol, with no credential; it writes nothing.
package stooq
