package main

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moomoo-trading/core/market"
)

// jst has no daylight saving, so a fixed zone is exact. Files are
// partitioned by JST calendar date: rotation then happens at midnight
// JST (quiet hours), not near the 09:55 nakane window.
var jst = time.FixedZone("JST", 9*60*60)

// csvHeader gained stored_ms in measurement-semantics stage 2
// (2026-12-18 design): the epoch-ms time the row batch was written
// and fsynced (stamped just before the flush; the 5s guard band in
// as-of reads absorbs the stamp-to-fsync gap). Files recorded
// before the change have only the first six columns; readers must
// key on header names, not column positions.
const csvHeader = "recv_ms,server_ms,symbol,bid,ask,status,stored_ms\n"

// maxPending bounds the in-memory batch between flushes. The flush
// ticker runs every second, so this only trips if flushing stalls.
const maxPending = 8192

// writer appends ticks to ticks-YYYYMMDD.csv (JST date). Past days are
// gzipped in the background; retention and a total-size cap bound disk
// use. It is not safe for concurrent use except for the background
// compression goroutines it spawns.
type writer struct {
	dir           string
	retentionDays int
	maxTotalBytes int64

	date string // JST date of the open file, YYYYMMDD
	file *os.File
	buf  *bufio.Writer

	// pending holds formatted rows without stored_ms, stamped as one
	// batch at flush time so stored_ms reflects persistence, not
	// receipt.
	pending []string

	wg sync.WaitGroup // background gzip jobs
}

func newWriter(dir string, retentionDays int, maxTotalBytes int64) (*writer, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	return &writer{dir: dir, retentionDays: retentionDays, maxTotalBytes: maxTotalBytes}, nil
}

func fileDate(t time.Time) string { return t.In(jst).Format("20060102") }

func (w *writer) pathFor(date string) string {
	return filepath.Join(w.dir, "ticks-"+date+".csv")
}

func (w *writer) currentPath() string {
	if w.date == "" {
		return "-"
	}
	return w.pathFor(w.date)
}

// write queues one tick for the next flush, rotating first if the
// JST date has changed. Rows reach disk (with stored_ms stamped) at
// flush, about once a second.
func (w *writer) write(tick market.Tick, recv time.Time) error {
	date := fileDate(recv)
	if date != w.date {
		if err := w.rotate(date); err != nil {
			return err
		}
	}
	w.pending = append(w.pending, fmt.Sprintf("%d,%d,%s,%s,%s,%s",
		recv.UnixMilli(), tick.Time.UnixMilli(), tick.Key.Symbol,
		tick.Bid.String(), tick.Ask.String(), tick.Status))
	if len(w.pending) >= maxPending {
		if err := w.flush(); err != nil {
			return err
		}
	}
	return nil
}

// rotate closes the current file (gzipping it in the background) and
// opens the file for date, appending if it already exists (restart).
func (w *writer) rotate(date string) error {
	if w.file != nil {
		prev := w.pathFor(w.date)
		if err := w.flush(); err != nil {
			return err
		}
		if err := w.file.Close(); err != nil {
			return fmt.Errorf("close %s: %w", prev, err)
		}
		w.file, w.buf = nil, nil
		w.compressAsync(prev)
	}

	path := w.pathFor(date)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	w.file, w.buf, w.date = f, bufio.NewWriterSize(f, 64<<10), date
	if info, err := f.Stat(); err == nil && info.Size() == 0 {
		if _, err := w.buf.WriteString(csvHeader); err != nil {
			return fmt.Errorf("write header: %w", err)
		}
	}
	log.Printf("recording to %s", path)
	return nil
}

// flush stamps pending rows with stored_ms, pushes them to disk and
// fsyncs, bounding crash loss to about one flush interval.
func (w *writer) flush() error {
	if w.file == nil {
		return nil
	}
	if len(w.pending) > 0 {
		storedMs := time.Now().UnixMilli()
		for _, line := range w.pending {
			if _, err := fmt.Fprintf(w.buf, "%s,%d\n", line, storedMs); err != nil {
				return fmt.Errorf("write tick: %w", err)
			}
		}
		w.pending = w.pending[:0]
	}
	if err := w.buf.Flush(); err != nil {
		return fmt.Errorf("flush: %w", err)
	}
	if err := w.file.Sync(); err != nil {
		return fmt.Errorf("sync: %w", err)
	}
	return nil
}

// close flushes and closes the current file and waits briefly for
// background compression. The current day stays uncompressed so a
// restart can append to it.
func (w *writer) close() error {
	var err error
	if w.file != nil {
		if e := w.flush(); e != nil {
			err = e
		}
		if e := w.file.Close(); e != nil && err == nil {
			err = e
		}
		w.file, w.buf = nil, nil
	}
	done := make(chan struct{})
	go func() { w.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		log.Printf("timed out waiting for background compression")
	}
	return err
}

func (w *writer) compressAsync(path string) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		if err := gzipFile(path); err != nil {
			log.Printf("compress %s: %v (raw file kept)", path, err)
			return
		}
		log.Printf("compressed %s.gz", path)
	}()
}

// gzipFile replaces path with path.gz, writing to a temp file first so
// a crash never leaves a truncated archive in place of the raw data.
func gzipFile(path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := path + ".gz.tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	gz, err := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err != nil {
		out.Close()
		return err
	}
	if _, err := io.Copy(gz, in); err != nil {
		out.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path+".gz"); err != nil {
		return err
	}
	return os.Remove(path)
}

// maintain compresses past-day raw files, deletes archives past the
// retention window, and deletes oldest archives until the total is
// under the cap. The current day's file is never touched.
func (w *writer) maintain(now time.Time) {
	today := fileDate(now)
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		log.Printf("maintain: read dir: %v", err)
		return
	}

	type archive struct {
		path string
		date string
		size int64
	}
	var archives []archive
	var total int64
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, "ticks-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		switch {
		case strings.HasSuffix(name, ".csv"):
			date := strings.TrimSuffix(strings.TrimPrefix(name, "ticks-"), ".csv")
			if date < today && date != w.date {
				w.compressAsync(filepath.Join(w.dir, name))
			}
		case strings.HasSuffix(name, ".csv.gz"):
			date := strings.TrimSuffix(strings.TrimPrefix(name, "ticks-"), ".csv.gz")
			archives = append(archives, archive{filepath.Join(w.dir, name), date, info.Size()})
			total += info.Size()
		case strings.HasSuffix(name, ".gz.tmp"):
			// Leftover from a crashed compression; the raw file is
			// still there and will be recompressed above.
			_ = os.Remove(filepath.Join(w.dir, name))
		}
	}

	sort.Slice(archives, func(i, j int) bool { return archives[i].date < archives[j].date })

	if w.retentionDays > 0 {
		cutoff := fileDate(now.AddDate(0, 0, -w.retentionDays))
		for len(archives) > 0 && archives[0].date < cutoff {
			if err := os.Remove(archives[0].path); err != nil {
				log.Printf("maintain: remove %s: %v", archives[0].path, err)
				break
			}
			log.Printf("maintain: deleted %s (older than %d days)", archives[0].path, w.retentionDays)
			total -= archives[0].size
			archives = archives[1:]
		}
	}

	for total > w.maxTotalBytes && len(archives) > 0 {
		if err := os.Remove(archives[0].path); err != nil {
			log.Printf("maintain: remove %s: %v", archives[0].path, err)
			break
		}
		log.Printf("maintain: deleted %s (archive cap %d MiB)", archives[0].path, w.maxTotalBytes>>20)
		total -= archives[0].size
		archives = archives[1:]
	}
}
