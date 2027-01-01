// Package databento is Trader's client for Databento's historical CME futures
// data (GLBX.MDP3, ADR-103): it quotes and fetches one contract's records, keeps
// every billed response exactly as received, and writes the raw files from it.
//
// It parses and maps only. It reads no environment: the transport supplies the
// API key through Credential. Only this package turns a Trader contract into
// Databento's raw symbol.
//
// A repeated streaming request is billed again, so the client never retries, and
// SaveResponse is called before a response is parsed.
//
// The request parameters and column names were checked on 2026-12-31 against
// Databento's public documentation, not against a real response
// (https://databento.com/docs/api-historical.http.md,
// https://databento.com/docs/schemas/instrument-definitions.md, ohlcv.md and
// status.md beside it). A wrong name fails closed, with the paid response
// already saved.
package databento
