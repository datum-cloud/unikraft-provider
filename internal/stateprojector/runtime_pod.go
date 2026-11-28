// This file follows the ukp-runtime pod on this node, so the processor knows
// when ukpd last started. Every guest is a child of ukpd and dies with it,
// and ukpd may not write a stop event for each one, so a window that began
// before that start could bill a guest that no longer runs. The processor
// settles such windows (processor.sweepRuntimeLocked), and a restart without
// a known start time drops the windows it restores (resume).

package stateprojector

import (
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// runtimePodLabel selects the ukp-runtime DaemonSet's pods.
	runtimePodLabel = "app"
	runtimePodValue = "ukp-runtime"
	// runtimeContainer is the ukpd container in that pod.
	runtimeContainer = "ukpd"
)

// runtimeTracker records the ukp-runtime pods scheduled on one node, fed by
// the cluster-wide Pod informer in watch.go.
type runtimeTracker struct {
	nodeName string

	mu     sync.Mutex
	synced bool
	pods   map[types.UID]runtimePod
}

type runtimePod struct {
	terminating bool
	// ukpdStartedAt is when the ukpd container last started; zero while it
	// is not running.
	ukpdStartedAt time.Time
}

func newRuntimeTracker(nodeName string) *runtimeTracker {
	return &runtimeTracker{nodeName: nodeName, pods: make(map[types.UID]runtimePod)}
}

func (r *runtimeTracker) matches(pod *corev1.Pod) bool {
	return pod != nil && r.nodeName != "" && pod.Spec.NodeName == r.nodeName &&
		pod.Labels[runtimePodLabel] == runtimePodValue
}

func (r *runtimeTracker) upsert(pod *corev1.Pod) {
	if !r.matches(pod) {
		return
	}
	rp := runtimePod{terminating: pod.DeletionTimestamp != nil}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == runtimeContainer && cs.State.Running != nil {
			rp.ukpdStartedAt = cs.State.Running.StartedAt.Time
		}
	}
	r.mu.Lock()
	r.pods[pod.UID] = rp
	r.mu.Unlock()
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

// ukpdStartedAt returns when ukpd on this node last started. It reports
// false while that is not settled: before the pod watch has synced, with no
// node name, with no ukp-runtime pod or more than one on the node, while the
// pod is terminating, or before ukpd runs.
func (r *runtimeTracker) ukpdStartedAt() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.synced || len(r.pods) != 1 {
		return time.Time{}, false
	}
	for _, rp := range r.pods {
		if rp.terminating || rp.ukpdStartedAt.IsZero() {
			return time.Time{}, false
		}
		return rp.ukpdStartedAt, true
	}
	return time.Time{}, false
}
