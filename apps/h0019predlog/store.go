package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Append-only JSONL storage. The forward log (h0019_log.jsonl) is
// never rewritten: corrections are superseding rows. The daily-mid
// cache is operational data (re-derivable from the public API), so
// a later row for the same date supersedes earlier ones on load.

type dailyCacheRow struct {
	Date      string  `json:"date"`
	Status    string  `json:"status"` // ok | empty | holiday_skip
	Mids      dayMids `json:"mids,omitempty"`
	FetchedAt string  `json:"fetched_at"`
}

func appendJSONL(path string, row any) error {
	// Measurement-semantics stage 2 (2026-12-18 design): forward-log
	// rows (map form) carry stored_at, stamped just before
	// append+fsync. The stamp-to-fsync gap is milliseconds; the 60s
	// guard band in as-of reads absorbs it. Rows recorded before
	// the change have no stored_at. The daily-mid cache (struct
	// form) is operational data and is not stamped.
	if m, ok := row.(map[string]any); ok {
		m["stored_at"] = time.Now().In(jst).Format(time.RFC3339)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	body, err := json.Marshal(row)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(body, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

func readLog(path string) ([]map[string]any, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var rows []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal(line, &row); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, sc.Err()
}

func readDailyCache(path string) (map[string]dailyCacheRow, error) {
	out := map[string]dailyCacheRow{}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var row dailyCacheRow
		if err := json.Unmarshal(line, &row); err != nil {
			return nil, err
		}
		out[row.Date] = row // last row wins (cache only, not the log)
	}
	return out, sc.Err()
}

func logHas(rows []map[string]any, typ, date string) bool {
	for _, r := range rows {
		if r["type"] == typ && r["date"] == date {
			return true
		}
	}
	return false
}
