package main

import (
	"context"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/moomoo-trading/bot/internal/backfill"
	"github.com/moomoo-trading/bot/internal/backtestcmd"
	"github.com/moomoo-trading/bot/internal/config"
	"github.com/moomoo-trading/bot/internal/cotcmd"
	"github.com/moomoo-trading/bot/internal/driftcmd"
	"github.com/moomoo-trading/bot/internal/killcmd"
	"github.com/moomoo-trading/bot/internal/replaycmd"
	"github.com/moomoo-trading/bot/internal/tradescmd"
	"github.com/moomoo-trading/bot/internal/worker"
)

func main() {
	// Load configuration
	cfg := config.Load()

	// Subcommands run once and exit:
	//   bot backfill [flags]  download historical bars
	//   bot backtest [flags]  run a strategy over stored bars
	//   bot kill status|on|off  show or change the kill switches
	//   bot cot               download the CFTC positioning reports (COT)
	//   bot drift -deployment <id>  compare a deployment's trades with a backtest
	//   bot trades [flags]    write closed trades as CSV
	//   bot replay -deployment <id>  verify recorded decisions reproduce (read-only)
	if len(os.Args) > 1 {
		commands := map[string]func(context.Context, *config.Config, []string, io.Writer) error{
			"backfill": backfill.Run,
			"backtest": backtestcmd.Run,
			"kill":     killcmd.Run,
			"cot":      cotcmd.Run,
			"drift":    driftcmd.Run,
			"trades":   tradescmd.Run,
			"replay":   replaycmd.Run,
		}
		if run, ok := commands[os.Args[1]]; ok {
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			if err := run(ctx, cfg, os.Args[2:], os.Stdout); err != nil {
				log.Fatalf("%s failed: %v", os.Args[1], err)
			}
			return
		}
	}

	// Create context with cancellation
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Create worker
	w := worker.New(cfg)

	// Start worker
	if err := w.Start(ctx); err != nil {
		log.Fatalf("Failed to start worker: %v", err)
	}

	// Wait for interrupt signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	<-sigChan
	log.Println("Shutting down worker...")

	// Graceful shutdown
	if err := w.Stop(ctx); err != nil {
		log.Printf("Error during shutdown: %v", err)
	}

	log.Println("Worker stopped")
}
