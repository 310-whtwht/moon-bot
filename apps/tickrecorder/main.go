// Command tickrecorder records GMO Coin FX public ticker updates
// (bid/ask) to daily CSV files. It is a standalone data-collection
// process: it never trades, needs no API credentials (Public
// WebSocket), and does not touch the bot's database.
//
// See README.md in this directory for the file format, disk usage
// estimates, and how to run it.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moomoo-trading/core/broker/gmofx"
)

type config struct {
	symbols       []string
	dataDir       string
	wsURL         string
	retentionDays int
	maxTotalBytes int64
	dedup         bool
	heartbeat     time.Duration
}

func loadConfig() (config, error) {
	cfg := config{
		symbols:       []string{"USD_JPY", "EUR_JPY", "GBP_JPY", "AUD_JPY"},
		dataDir:       "/data",
		retentionDays: 730,
		maxTotalBytes: 50 << 30, // 50 GiB hard cap for compressed archives
		dedup:         true,
		heartbeat:     time.Minute,
	}
	if v := os.Getenv("TICK_SYMBOLS"); v != "" {
		cfg.symbols = nil
		for _, s := range strings.Split(v, ",") {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if !strings.Contains(s, "_") {
				return cfg, fmt.Errorf("invalid symbol %q (want e.g. USD_JPY)", s)
			}
			cfg.symbols = append(cfg.symbols, s)
		}
		if len(cfg.symbols) == 0 {
			return cfg, fmt.Errorf("TICK_SYMBOLS is empty")
		}
	}
	if v := os.Getenv("TICK_DATA_DIR"); v != "" {
		cfg.dataDir = v
	}
	cfg.wsURL = os.Getenv("GMO_PUBLIC_WS_URL")
	if v := os.Getenv("TICK_RETENTION_DAYS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("invalid TICK_RETENTION_DAYS %q", v)
		}
		cfg.retentionDays = n
	}
	// TICK_DEDUP=off restores record-everything (rollback switch).
	if v := os.Getenv("TICK_DEDUP"); v != "" {
		switch strings.ToLower(v) {
		case "on", "true", "1":
			cfg.dedup = true
		case "off", "false", "0":
			cfg.dedup = false
		default:
			return cfg, fmt.Errorf("invalid TICK_DEDUP %q (want on/off)", v)
		}
	}
	if v := os.Getenv("TICK_HEARTBEAT_SEC"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("invalid TICK_HEARTBEAT_SEC %q", v)
		}
		cfg.heartbeat = time.Duration(n) * time.Second
	}
	if v := os.Getenv("TICK_MAX_TOTAL_MB"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return cfg, fmt.Errorf("invalid TICK_MAX_TOTAL_MB %q", v)
		}
		cfg.maxTotalBytes = n << 20
	}
	return cfg, nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if err := run(); err != nil {
		log.Fatalf("tickrecorder: %v", err)
	}
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	w, err := newWriter(cfg.dataDir, cfg.retentionDays, cfg.maxTotalBytes)
	if err != nil {
		return err
	}
	// Compress leftovers from previous days and enforce retention/cap
	// before recording starts (also covers crash recovery).
	w.maintain(time.Now())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client := gmofx.New(gmofx.Options{PublicWSURL: cfg.wsURL})
	ticks, err := client.SubscribeTicks(ctx, cfg.symbols)
	if err != nil {
		return err
	}
	log.Printf("recording %s to %s (retention %dd, archive cap %d MiB, dedup=%v heartbeat=%s)",
		strings.Join(cfg.symbols, ","), cfg.dataDir, cfg.retentionDays, cfg.maxTotalBytes>>20,
		cfg.dedup, cfg.heartbeat)

	flush := time.NewTicker(time.Second)
	defer flush.Stop()
	stats := time.NewTicker(time.Minute)
	defer stats.Stop()
	maintain := time.NewTicker(time.Hour)
	defer maintain.Stop()

	var filter *dedupFilter
	if cfg.dedup {
		filter = newDedupFilter(cfg.heartbeat)
	}
	counts := map[string]int64{}   // recorded rows per symbol
	received := map[string]int64{} // received ticks per symbol
	var total, totalReceived int64
	var lastTick time.Time
	lastDate := ""

	for {
		select {
		case <-ctx.Done():
			log.Printf("shutting down: %d ticks recorded this run", total)
			return w.close()
		case tick, ok := <-ticks:
			if !ok {
				// SubscribeTicks only closes when ctx is cancelled.
				return w.close()
			}
			recv := time.Now()
			received[tick.Key.Symbol]++
			totalReceived++
			lastTick = recv
			if date := fileDate(recv); date != lastDate {
				if lastDate != "" && filter != nil {
					filter.reset() // rotation: first row per symbol always recorded
				}
				lastDate = date
			}
			if filter != nil && !filter.accept(tick, recv) {
				continue
			}
			if err := w.write(tick, recv); err != nil {
				return err
			}
			counts[tick.Key.Symbol]++
			total++
		case <-flush.C:
			if err := w.flush(); err != nil {
				return err
			}
		case <-stats.C:
			log.Printf("stats: received=%d recorded=%d %s last_tick_age=%s file=%s",
				totalReceived, total, formatCounts(counts), ageString(lastTick), w.currentPath())
		case now := <-maintain.C:
			w.maintain(now)
		}
	}
}

func formatCounts(counts map[string]int64) string {
	symbols := make([]string, 0, len(counts))
	for s := range counts {
		symbols = append(symbols, s)
	}
	sort.Strings(symbols)
	parts := make([]string, 0, len(symbols))
	for _, s := range symbols {
		parts = append(parts, fmt.Sprintf("%s=%d", s, counts[s]))
	}
	return strings.Join(parts, " ")
}

func ageString(last time.Time) string {
	if last.IsZero() {
		return "never"
	}
	return time.Since(last).Round(time.Second).String()
}
