// dispatchd serves the dispatch engine over HTTP. See internal/server for the API.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/dispatch"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/server"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	configs := flag.String("configs", "configs", "configs folder")
	design := flag.String("design", "platform", "dispatch design")
	speed := flag.Float64("speed", 0.1, "wall seconds per simulated second of model latency")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	w, err := workload.Load(*configs + "/world.json")
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	dc, err := dispatch.LoadConfig(*configs + "/designs.json")
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	d, err := dc.Design(*design)
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	s := server.New(w, d, dc.Policy, *speed, log)
	srv := &http.Server{Addr: *addr, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Info("listening", "addr", *addr, "design", *design)
	if err := srv.ListenAndServe(); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
