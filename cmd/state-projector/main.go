// Command state-projector is a per-node agent that turns the Unikraft
// runtime's vm.state_change lifecycle stream into windowed,
// project-attributed usage records for per-second billing. See
// internal/stateprojector for how it works.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.datum.net/unikraft-provider/internal/stateprojector"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds | log.LUTC)

	var (
		// /var/run/ukp, not /run/ukp: this ships on distroless/static, where
		// the two are separate real directories rather than a symlink pair,
		// and the ukp-run hostPath is mounted at /var/run/ukp.
		eventsPath    = flag.String("events-path", "/var/run/ukp/vm-state.events", "path to tail for vm.state_change events; ukpd's file-type log sink writes here")
		outputPath    = flag.String("output", "/var/run/ukp/vm-state.usage", "path to append windowed usage JSONL (must be on a hostPath Vector can read)")
		flushInterval = flag.Duration("flush-interval", 5*time.Minute, "how often open running windows are flushed as incremental records")
		statsInterval = flag.Duration("stats-interval", time.Minute, "how often the stats heartbeat line is logged")
		kubeconfig    = flag.String("kubeconfig", "", "optional path to a kubeconfig; defaults to in-cluster config")
		debug         = flag.Bool("debug", false, "log every event, attribution and pod-index change")
		rotateSizeMB  = flag.Int64("rotate-size-mb", 64, "rotate the output file once it reaches this size (megabytes)")
		rotateMaxAge  = flag.Duration("rotate-max-age", 48*time.Hour, "delete a rotated file once it is this old; a disk-safety backstop, not the primary cleanup path (that's Vector's)")
		rotateMaxKeep = flag.Int("rotate-max-files", 1, "keep at most this many rotated files, whatever their age; 0 keeps them until rotate-max-age")
		nodeName      = flag.String("node-name", os.Getenv("NODE_NAME"), "the node this runs on, to find the ukp-runtime pod beside it; defaults to $NODE_NAME")
		runtimeNS     = flag.String("runtime-namespace", "unikraft-system", "namespace of the ukp-runtime pods")
		runtimeLabel  = flag.String("runtime-pod-label", "app=ukp-runtime", "label (key=value) that selects the ukp-runtime pods")
	)
	flag.Parse()

	svc, err := stateprojector.New(stateprojector.Config{
		EventsPath:       *eventsPath,
		OutputPath:       *outputPath,
		FlushInterval:    *flushInterval,
		StatsInterval:    *statsInterval,
		KubeconfigPath:   *kubeconfig,
		Debug:            *debug,
		RotateSizeBytes:  *rotateSizeMB * 1024 * 1024,
		RotateMaxAge:     *rotateMaxAge,
		RotateMaxFiles:   *rotateMaxKeep,
		NodeName:         *nodeName,
		RuntimeNamespace: *runtimeNS,
		RuntimePodLabel:  *runtimeLabel,
	})
	if err != nil {
		log.Fatalf("boot fatal=%v", err)
	}

	hostname, _ := os.Hostname()
	svc.LogBoot(hostname)

	// SIGTERM ends Run cleanly: the last checkpoint is on disk and the lock
	// is released before the process exits.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := svc.Run(ctx); err != nil {
		log.Fatalf("run fatal=%v", err)
	}
	log.Printf("shutdown done")
}
