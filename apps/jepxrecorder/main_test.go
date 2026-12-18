package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func fixtureCSV() []byte {
	var b strings.Builder
	b.WriteString("header,slot,x,x,x,system,x,x,tokyo\n")
	for _, d := range []string{"2026/12/13", "2026/12/14"} {
		price := 10.0
		if d == "2026/12/14" {
			price = 12.0
		}
		for slot := 1; slot <= 48; slot++ {
			fmt.Fprintf(&b, "%s,%d,0,0,0,%.2f,0,0,%.2f\n", d, slot, price-1, price)
		}
	}
	return []byte(b.String())
}

func TestParseAndBuild(t *testing.T) {
	delivery := time.Date(2026, 12, 14, 0, 0, 0, 0, jst)
	cur, prev, err := parseCSV(fixtureCSV(), delivery)
	if err != nil {
		t.Fatal(err)
	}
	row := buildRow(delivery, delivery.Add(-6*time.Hour), cur, prev)
	if *row.TokyoMeanYenKwh != 12.0 {
		t.Fatalf("mean=%v", *row.TokyoMeanYenKwh)
	}
	if row.TokyoChangePct == nil || *row.TokyoChangePct != 20.0 {
		t.Fatalf("change=%v", row.TokyoChangePct)
	}
}

func TestParseMissingDay(t *testing.T) {
	delivery := time.Date(2026, 12, 15, 0, 0, 0, 0, jst)
	if _, _, err := parseCSV(fixtureCSV(), delivery); err == nil {
		t.Fatal("want error for unpublished day")
	}
}

func TestFiscalYear(t *testing.T) {
	if fiscalYear(time.Date(2027, 3, 31, 0, 0, 0, 0, jst)) != 2026 {
		t.Fatal("Mar 2027 should be FY2026")
	}
	if fiscalYear(time.Date(2027, 4, 1, 0, 0, 0, 0, jst)) != 2027 {
		t.Fatal("Apr 2027 should be FY2027")
	}
}

func TestAppendRefusesPast(t *testing.T) {
	now := time.Date(2026, 12, 13, 18, 30, 0, 0, jst)
	row := Row{Date: "2026-12-12"}
	if err := appendRow(t.TempDir()+"/log.jsonl", row, now); err == nil {
		t.Fatal("want refusal for past date")
	}
	row.Date = "2026-12-14"
	path := t.TempDir() + "/log.jsonl"
	if err := appendRow(path, row, now); err != nil {
		t.Fatalf("tomorrow should append: %v", err)
	}
	rows, err := readRows(path)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	if _, err := time.Parse(time.RFC3339, rows[0].StoredAt); err != nil {
		t.Fatalf("stored_at=%q err=%v", rows[0].StoredAt, err)
	}
}
