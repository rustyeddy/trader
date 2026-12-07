// Package alpaca downloads Alpaca's daily stock bars from its consolidated (SIP)
// feed, keeps them in the raw store as monthly files, and reads those files back
// as one snapshot (ADR-098). It parses and maps only, into the
// marketdata.SourcePartition the market-data service converts to canonical bars;
// it rejects nothing for market reasons and sets no opening or availability time.
//
// Every request names its data explicitly: timeframe=1Day, feed=sip and
// adjustment=split,dividend (Feed, Adjustment). A request's end is at least
// MinRequestAge old, as Alpaca's free plan requires for SIP history.
//
// Alpaca stamps a daily bar at midnight America/New_York of its session date
// (04:00Z or 05:00Z). Its open, high, low and close are the regular session's, but
// its volume also counts trades outside it, and since 2026-12-06 the SIP feed has
// an overnight session (21:00 to 04:00 New York), so a bar is taken as complete
// only FinalAfter its stamp: 04:15 New York the next day.
//
// The raw files sit beside the plain partitions an earlier IEX download left
// (alpaca/raw/<SYM>/<YYYY>/<MM>/<SYM>-<YYYY>-<MM>-d1.csv), with the feed and
// adjustment in the name and in the first line, so the two are never mixed:
//
//	alpaca/raw/SPY/2024/03/SPY-2024-03-d1-sip-split-dividend.csv
//
//	# schema=alpaca-bars-v1 source=alpaca symbol=SPY timeframe=1Day feed=sip adjustment=split,dividend year=2024 month=03 retrieved=2026-12-06T15:04:05Z
//	t,o,h,l,c,v,n,vw
//	2024-03-01T05:00:00Z,508.98,513.29,508.56,512.85,76805900,839213,511.66
//
// The numbers are Alpaca's JSON text, unchanged. An adjusted history changes
// whenever a dividend goes ex, so a download replaces every month, and all months
// carry its retrieval time: files of two downloads are refused, never joined. The
// IEX files are never read or written.
package alpaca
