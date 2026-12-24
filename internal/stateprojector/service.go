// Package stateprojector turns the Unikraft runtime's vm.state_change
// lifecycle stream into windowed, project-attributed usage records for
// per-second billing.
//
// The runtime (ukpd) is single-user and vendor-built: its events carry a
// runtime instance uuid and an old/new state, but no notion of a Datum
// project. This package bridges that gap on the node by resolving each
// uuid to a project/instance/resources via the provider Pod whose container
// status containerID matches it (see pod_index.go), then windowing the
// running time and appending one record per window to a JSONL file for a
// Vector agent to tail.
//
// Files are split by responsibility: namespace_index.go and pod_index.go
// build the attribution index off a Kubernetes watch (watch.go); window.go
// and processor.go turn events into windowed records; checkpoint.go keeps
// that state across restarts and lock.go keeps a second projector out;
// writer.go appends records and owns rotation; file_source.go tails ukpd's
// file-type log sink for events. It sits behind two interfaces (eventSource,
// which this file declares, and eventHandler, which file_source.go
// declares) — a different
// transport is a second implementation of eventSource, a change to this
// file's wiring in New only, nothing in processor.go.
package stateprojector

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// eventSource drives an eventHandler with decoded events until ctx is done,
// owning any setup its transport needs. It starts at from, the position the
// handler's restored state reaches. Satisfied by *fileSource; kept as an
// interface so a different transport is a drop-in second implementation,
// changing only which constructor New calls below.
type eventSource interface {
	Run(ctx context.Context, from position) error
}

// Config holds every user-facing setting; cmd/state-projector/main.go owns
// flag parsing and passes the result in here.
type Config struct {
	EventsPath      string
	OutputPath      string
	FlushInterval   time.Duration
	StatsInterval   time.Duration
	KubeconfigPath  string
	Debug           bool
	RotateSizeBytes int64
	RotateMaxAge    time.Duration
	RotateMaxFiles  int
	// NodeName is the node this projector runs on, used to find the
	// ukp-runtime pod beside it and follow when ukpd starts (see
	// runtime_pod.go).
	NodeName string
	// RuntimeNamespace and RuntimePodLabel (key=value) select the
	// ukp-runtime pods; empty keeps the defaults in runtime_pod.go.
	RuntimeNamespace string
	RuntimePodLabel  string
}

// runtimeWait bounds how long a restart waits to learn when ukpd last
// started before it drops the restored windows instead.
var runtimeWait = 2 * time.Minute

// Service is the running state-projector: a Kubernetes attribution watch, an
// event processor, and a tailer of ukpd's events file, wired together.
type Service struct {
	cfg       Config
	clientset kubernetes.Interface

	namespaces *namespaceIndex
	pods       *podIndex
	proc       *processor
	store      *checkpointStore
	runtime    *runtimeTracker
	source     eventSource
	lockPath   string
	stats      *stats
}

// New builds a Service from cfg, without starting anything yet.
func New(cfg Config) (*Service, error) {
	restCfg, err := k8sClientConfig(cfg.KubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("k8s config: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("k8s client: %w", err)
	}

	st := &stats{}
	namespaces := newNamespaceIndex()
	pods := newPodIndex(namespaces, st, cfg.Debug)
	out := newOutputWriter(cfg.OutputPath, cfg.RotateSizeBytes, cfg.RotateMaxAge, st)
	out.rotateMaxFiles = cfg.RotateMaxFiles
	store := newCheckpointStore(cfg.EventsPath)
	proc := newProcessor(pods, out, store, st, cfg.Debug, cfg.FlushInterval)
	source := newFileSource(cfg.EventsPath, proc, st)
	runtime := newRuntimeTracker(cfg.NodeName)
	if cfg.RuntimeNamespace != "" {
		runtime.namespace = cfg.RuntimeNamespace
	}
	if cfg.RuntimePodLabel != "" {
		key, value, err := parseLabel(cfg.RuntimePodLabel)
		if err != nil {
			return nil, err
		}
		runtime.labelKey, runtime.labelValue = key, value
	}
	proc.runtime = runtime.state

	return &Service{
		cfg:        cfg,
		clientset:  clientset,
		namespaces: namespaces,
		pods:       pods,
		proc:       proc,
		store:      store,
		runtime:    runtime,
		source:     source,
		lockPath:   cfg.EventsPath + ".lock",
		stats:      st,
	}, nil
}

// parseLabel splits a key=value label selector. Both sides must be set: an
// empty value would match every pod that lacks the label.
func parseLabel(s string) (string, string, error) {
	key, value, ok := strings.Cut(s, "=")
	key, value = strings.TrimSpace(key), strings.TrimSpace(value)
	if !ok || key == "" || value == "" {
		return "", "", fmt.Errorf("runtime pod label %q: want key=value", s)
	}
	return key, value, nil
}

func k8sClientConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}

// Run starts the attribution watch, waits for the node's state-projector
// lock, restores the checkpoint, then starts the periodic flush loop and the
// stats heartbeat, and finally blocks running the event source (the
// events-file tailer) until ctx is done or it fails. It releases the lock
// only after the flush loop has stopped, so a successor never loads a
// checkpoint this run is still writing.
func (s *Service) Run(ctx context.Context) error {
	defer runtime.HandleCrash()

	if err := os.MkdirAll(filepath.Dir(s.cfg.OutputPath), 0o755); err != nil {
		return fmt.Errorf("mkdir output dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.cfg.EventsPath), 0o755); err != nil {
		return fmt.Errorf("mkdir events dir: %w", err)
	}

	// Started before the lock wait, so attribution is ready sooner.
	go watchCluster(ctx, s.clientset, s.pods, s.namespaces, s.runtime)

	unlock, err := acquireLock(ctx, s.lockPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer unlock()

	from := s.restore(ctx)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		s.proc.periodicFlush(ctx)
	}()
	go logHeartbeat(ctx, s.stats, statsSource{
		indexedInstances: s.pods.len,
		openWindows:      s.proc.openWindows,
		pendingRecords:   s.proc.pendingRecords,
	}, s.cfg.StatsInterval)

	err = s.source.Run(ctx, from)
	cancel()
	<-flushDone
	return err
}

// restore loads the checkpoint into the processor and returns the
// events-file position to resume reading at. With no usable checkpoint it
// falls back to the offset file earlier versions wrote, with no open
// windows, which is how every restart behaved before the checkpoint existed.
func (s *Service) restore(ctx context.Context) position {
	cp, found, err := s.store.load()
	if err != nil {
		log.Printf("checkpoint ALERT=unreadable path=%s err=%v (starting without open windows)", s.store.path, err)
	}
	legacy, hasLegacy := s.store.legacyOffset()
	if !found {
		log.Printf("checkpoint none path=%s legacy_offset=%d (starting without open windows)", s.store.path, legacy)
		return position{Offset: legacy}
	}
	env := resumeEnv{bootID: s.store.bootID, legacyOffset: legacy, hasLegacy: hasLegacy}
	if fi, err := os.Stat(s.cfg.EventsPath); err == nil {
		env.events = fi
	}
	if len(cp.Windows) > 0 {
		_, env.ukpdKnown = s.waitForRuntime(ctx)
	}
	kept, reason := resume(cp, env)
	if reason != "" && len(cp.Windows) > 0 {
		log.Printf("window ALERT=restore_discarded reason=%s windows=%d "+
			"(their instances are billed again from their next running event)", reason, len(cp.Windows))
	}
	s.proc.restore(kept)
	return kept.Events
}

// waitForRuntime waits, up to runtimeWait, until the pod watch knows when
// ukpd on this node last started. Waiting also lets the pod watch sync, so
// windows opened while reading the backlog are attributed.
func (s *Service) waitForRuntime(ctx context.Context) (time.Time, bool) {
	if s.cfg.NodeName == "" {
		log.Printf("checkpoint warn=no_node_name (cannot tell whether ukpd restarted; restored windows will be dropped)")
		return time.Time{}, false
	}
	deadline := time.Now().Add(runtimeWait)
	for {
		if started, ok := s.runtime.ukpdStartedAt(); ok {
			log.Printf("checkpoint runtime node=%s ukpd_started_at=%s", s.cfg.NodeName, started.Format(time.RFC3339))
			return started, true
		}
		if time.Now().After(deadline) {
			return time.Time{}, false
		}
		select {
		case <-ctx.Done():
			return time.Time{}, false
		case <-time.After(time.Second):
		}
	}
}

// LogBoot logs the resolved configuration before anything can fail: a
// projector pointed at the wrong events path looks exactly like an idle
// one, and this line is what distinguishes them.
func (s *Service) LogBoot(hostname string) {
	authMode := "in-cluster"
	if s.cfg.KubeconfigPath != "" {
		authMode = "kubeconfig=" + s.cfg.KubeconfigPath
	}
	log.Printf("boot node=%s node_name=%s runtime_pods=%s/%s=%s events_path=%s output=%s flush_interval=%s stats_interval=%s auth=%s debug=%t on_state=%q rotate_size_mb=%d rotate_max_age=%s",
		hostname, s.cfg.NodeName, s.runtime.namespace, s.runtime.labelKey, s.runtime.labelValue, s.cfg.EventsPath, s.cfg.OutputPath, s.cfg.FlushInterval, s.cfg.StatsInterval, authMode, s.cfg.Debug,
		onState, s.cfg.RotateSizeBytes/(1024*1024), s.cfg.RotateMaxAge)
}
