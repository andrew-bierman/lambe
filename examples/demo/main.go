// Command demo opens Lambe's dashboard with sample data and no daemon.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/andrew-bierman/lambe/internal/surface/tui"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := tui.RunDemo(ctx); err != nil {
		log.Fatal(err)
	}
}
