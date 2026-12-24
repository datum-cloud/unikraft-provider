// This file follows the ukp-runtime pod on this node, so the processor knows
// when ukpd last started. Every guest is a child of ukpd and dies with it,
// and ukpd may not write a stop event for each one, so a window that began
// before that start could bill a guest that no longer runs. The processor
// settles such windows (processor.sweepRuntimeLocked), and a restart without
// a known start time drops the windows it restores (resume).

package stateprojector

import (
	"log"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// runtimeNamespace and runtimePodLabel=runtimePodValue select the
	// ukp-runtime DaemonSet's pods by default; Config can override them.
	runtimeNamespace = "unikraft-system"
	runtimePodLabel  = "app"
	runtimePodValue  = "ukp-runtime"
	// runtimeContainer is the ukpd container in that pod.
	runtimeContainer = "ukpd"
)

// runtimeTracker records the ukp-runtime pods scheduled on one node, fed by
// the cluster-wide Pod informer in watch.go.
type runtimeTracker struct {
	nodeName   string
	namespace  string
	labelKey   string
	labelValue string

	mu     sync.Mutex
	synced bool
	pods   map[types.UID]runtimePod
}

type runtimePod struct {
	// ukpdStartedAt is when the ukpd container last started; zero while it
	// is not running.
	ukpdStartedAt time.Time
}

func newRuntimeTracker(nodeName string) *runtimeTracker {
	return &runtimeTracker{
		nodeName:   nodeName,
		namespace:  runtimeNamespace,
		labelKey:   runtimePodLabel,
		labelValue: runtimePodValue,
		pods:       make(map[types.UID]runtimePod),
	}
}

func (r *runtimeTracker) matches(pod *corev1.Pod) bool {
	return pod != nil && r.nodeName != "" && pod.Spec.NodeName == r.nodeName &&
		pod.Namespace == r.namespace && pod.Labels[r.labelKey] == r.labelValue
}

// runtimeStatus is what the projector knows about ukpd on its node.
type runtimeStatus int

const (
	// runtimeUnknown: no node name, the pod watch has not synced, or ukpd
	// runs in more than one ukp-runtime pod on the node.
	runtimeUnknown runtimeStatus = iota
	// runtimeDown: no ukpd container runs on the node, because there is no
	// ukp-runtime pod or its ukpd is restarting or has exited. Every guest
	// is dead.
	runtimeDown
	// runtimeUp: ukpd runs, and the start time is known.
	runtimeUp
)

func (s runtimeStatus) String() string {
	switch s {
	case runtimeDown:
		return "down"
	case runtimeUp:
		return "up"
	}
	return "unknown"
}

func (r *runtimeTracker) upsert(pod *corev1.Pod) {
	if !r.matches(pod) {
		return
	}
	// A terminating pod counts while its ukpd runs: ukpd and its guests
	// live through the grace period, parking or stopping guests as it goes.
	var rp runtimePod
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == runtimeContainer && cs.State.Running != nil {
			rp.ukpdStartedAt = cs.State.Running.StartedAt.Time
		}
	}
	r.mu.Lock()
	r.pods[pod.UID] = rp
	running := 0
	for _, p := range r.pods {
		if !p.ukpdStartedAt.IsZero() {
			running++
		}
	}
	r.mu.Unlock()
	if running > 1 {
		log.Printf("runtime warn=multiple_ukpd node=%s running=%d (the start of ukpd is unknown until one is left)", r.nodeName, running)
	}
}

func (r *runtimeTracker) delete(pod *corev1.Pod) {
	if !r.matches(pod) {
		return
	}
	r.mu.Lock()
	delete(r.pods, pod.UID)
	r.mu.Unlock()
}

func (r *runtimeTracker) markSynced() {
	r.mu.Lock()
	r.synced = true
	r.mu.Unlock()
}

// state reports whether ukpd on this node runs, and when it last started.
func (r *runtimeTracker) state() (runtimeStatus, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nodeName == "" || !r.synced {
		return runtimeUnknown, time.Time{}
	}
	var running []time.Time
	for _, rp := range r.pods {
		if !rp.ukpdStartedAt.IsZero() {
			running = append(running, rp.ukpdStartedAt)
		}
	}
	switch len(running) {
	case 0:
		return runtimeDown, time.Time{}
	case 1:
		return runtimeUp, running[0]
	}
	return runtimeUnknown, time.Time{}
}

// ukpdStartedAt returns when ukpd on this node last started, and false
// unless it runs.
func (r *runtimeTracker) ukpdStartedAt() (time.Time, bool) {
	status, started := r.state()
	return started, status == runtimeUp
}
