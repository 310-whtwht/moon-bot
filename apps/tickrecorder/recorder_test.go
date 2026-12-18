package main

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moomoo-trading/core/market"
	"github.com/shopspring/decimal"
)

func testTick(symbol, bid, ask string, server time.Time) market.Tick {
	return market.Tick{
		Key:    market.InstrumentKey{Broker: "gmo", Symbol: symbol},
		Bid:    decimal.RequireFromString(bid),
		Ask:    decimal.RequireFromString(ask),
		Time:   server,
		Status: market.StatusOpen,
	}
}

func TestWriteAndRotate(t *testing.T) {
	dir := t.TempDir()
	w, err := newWriter(dir, 730, 50<<30)
	if err != nil {
		t.Fatal(err)
	}
	day1 := time.Date(2026, 12, 14, 9, 55, 0, 123_000_000, jst)
	if err := w.write(testTick("USD_JPY", "161.315", "161.481", day1), day1); err != nil {
		t.Fatal(err)
	}
	day2 := day1.Add(24 * time.Hour)
	if err := w.write(testTick("EUR_JPY", "173.973", "174.082", day2), day2); err != nil {
		t.Fatal(err)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}

	// Day 1 was rotated away and gzipped in the background.
	gzPath := filepath.Join(dir, "ticks-20261214.csv.gz")
	f, err := os.Open(gzPath)
	if err != nil {
		t.Fatalf("expected compressed day1 file: %v", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(body), "\n"), "\n")
	if len(lines) != 2 || lines[0]+"\n" != csvHeader {
		t.Fatalf("day1 content: %q", body)
	}
	fields := strings.Split(lines[1], ",")
	if len(fields) != 7 || strings.Join(fields[:6], ",") != "1797209700123,1797209700123,USD_JPY,161.315,161.481,OPEN" {
		t.Errorf("day1 row fields: %q", lines[1])
	}
	storedMs, err := strconv.ParseInt(fields[6], 10, 64)
	if err != nil || storedMs < 1797209700123 {
		t.Errorf("stored_ms=%q err=%v, want >= recv_ms", fields[6], err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ticks-20261214.csv")); !os.IsNotExist(err) {
		t.Errorf("raw day1 file should be removed after compression")
	}

	// Day 2 is still raw (current day) with its own header.
	raw, err := os.ReadFile(filepath.Join(dir, "ticks-20261215.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), csvHeader) || !strings.Contains(string(raw), "EUR_JPY,173.973,174.082") {
		t.Errorf("unexpected day2 content: %q", raw)
	}
}

func TestAppendOnRestartKeepsSingleHeader(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, jst)
	for i := 0; i < 2; i++ {
		w, err := newWriter(dir, 730, 50<<30)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.write(testTick("USD_JPY", "161.300", "161.310", now), now); err != nil {
			t.Fatal(err)
		}
		if err := w.close(); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "ticks-20261214.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), csvHeader) != 1 {
		t.Errorf("expected exactly one header, got: %q", raw)
	}
	if strings.Count(string(raw), "USD_JPY") != 2 {
		t.Errorf("expected two tick rows, got: %q", raw)
	}
}

func TestMaintainRetentionAndCap(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, jst)
	// Archives: one past retention, two recent; cap forces one more out.
	files := map[string]int{
		"ticks-20200101.csv.gz": 100, // past 730d retention
		"ticks-20261210.csv.gz": 100,
		"ticks-20261211.csv.gz": 100,
		"ticks-20261212.csv.gz": 100,
	}
	for name, size := range files {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Leftover raw file from a previous day and a crashed temp file.
	if err := os.WriteFile(filepath.Join(dir, "ticks-20261213.csv"), []byte(csvHeader), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ticks-20261213.csv.gz.tmp"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}

	w, err := newWriter(dir, 730, 250) // cap: 250 bytes
	if err != nil {
		t.Fatal(err)
	}
	w.maintain(now)
	if err := w.close(); err != nil { // waits for background gzip
		t.Fatal(err)
	}

	for _, gone := range []string{
		"ticks-20200101.csv.gz", // retention
		"ticks-20261210.csv.gz", // oldest, removed by cap (300 > 250)
		"ticks-20261213.csv",    // compressed
		"ticks-20261213.csv.gz.tmp",
	} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s should have been removed", gone)
		}
	}
	for _, kept := range []string{
		"ticks-20261211.csv.gz",
		"ticks-20261212.csv.gz",
		"ticks-20261213.csv.gz",
	} {
		if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
			t.Errorf("%s should exist: %v", kept, err)
		}
	}
}

// Rows are stamped with stored_ms at flush time, not at receipt:
// before flush nothing is on disk, after flush stored_ms >= recv_ms.
func TestStoredMsStampedAtFlush(t *testing.T) {
	dir := t.TempDir()
	w, err := newWriter(dir, 730, 50<<30)
	if err != nil {
		t.Fatal(err)
	}
	recv := time.Now().In(jst).Add(-2 * time.Second)
	if err := w.write(testTick("USD_JPY", "161.300", "161.310", recv), recv); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ticks-"+fileDate(recv)+".csv")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "USD_JPY") {
		t.Errorf("row on disk before flush: %q", raw)
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("content: %q", raw)
	}
	fields := strings.Split(lines[1], ",")
	if len(fields) != 7 {
		t.Fatalf("fields: %q", lines[1])
	}
	recvMs, _ := strconv.ParseInt(fields[0], 10, 64)
	storedMs, err := strconv.ParseInt(fields[6], 10, 64)
	if err != nil || storedMs < recvMs+1500 {
		t.Errorf("recv_ms=%d stored_ms=%d err=%v, want stored about 2s after recv", recvMs, storedMs, err)
	}
}
