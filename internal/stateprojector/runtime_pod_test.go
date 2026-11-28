package stateprojector

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func runtimePodOn(uid, node string, startedAt time.Time) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Labels: map[string]string{runtimePodLabel: runtimePodValue}},
		Spec:       corev1.PodSpec{NodeName: node},
	}
	if !startedAt.IsZero() {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  runtimeContainer,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(startedAt)}},
		}}
	}
	return pod
}

func TestRuntimeTrackerKnowsUkpdStartOnlyWhenSettled(t *testing.T) {
	started := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

	r := newRuntimeTracker("node-1")
	r.upsert(runtimePodOn("a", "node-1", started))
	if _, ok := r.ukpdStartedAt(); ok {
		t.Error("known before the pod watch synced")
	}
	r.markSynced()
	if got, ok := r.ukpdStartedAt(); !ok || !got.Equal(started) {
		t.Errorf("ukpdStartedAt() = %s, %t; want %s, true", got, ok, started)
	}

	// Pods on other nodes and other pods on this node do not count.
	r.upsert(runtimePodOn("b", "node-2", started.Add(time.Hour)))
	other := runtimePodOn("c", "node-1", started.Add(time.Hour))
	other.Labels = map[string]string{"app": "something-else"}
	r.upsert(other)
	if got, ok := r.ukpdStartedAt(); !ok || !got.Equal(started) {
		t.Errorf("unrelated pods changed the answer: %s, %t", got, ok)
	}

	// A replacement in progress is not settled.
	terminating := runtimePodOn("a", "node-1", started)
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	r.upsert(terminating)
	if _, ok := r.ukpdStartedAt(); ok {
		t.Error("known while the runtime pod terminates")
	}
	r.delete(terminating)
	r.upsert(runtimePodOn("d", "node-1", time.Time{}))
	if _, ok := r.ukpdStartedAt(); ok {
		t.Error("known before ukpd runs in the new pod")
	}
	r.upsert(runtimePodOn("d", "node-1", started.Add(2*time.Hour)))
	if got, ok := r.ukpdStartedAt(); !ok || !got.Equal(started.Add(2*time.Hour)) {
		t.Errorf("new pod's ukpd start = %s, %t", got, ok)
	}
}

func TestRuntimeTrackerWithoutNodeNameKnowsNothing(t *testing.T) {
	r := newRuntimeTracker("")
	r.upsert(runtimePodOn("a", "node-1", time.Now()))
	r.markSynced()
	if _, ok := r.ukpdStartedAt(); ok {
		t.Error("known without a node name")
	}
}

// Two ukp-runtime pods on one node means a replacement is in progress, so
// which ukpd the guests belong to is not settled.
func TestRuntimeTrackerWithTwoPodsKnowsNothing(t *testing.T) {
	started := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	r := newRuntimeTracker("node-1")
	r.upsert(runtimePodOn("a", "node-1", started))
	r.upsert(runtimePodOn("b", "node-1", started.Add(time.Hour)))
	r.markSynced()
	if _, ok := r.ukpdStartedAt(); ok {
		t.Error("known with two ukp-runtime pods on the node")
	}
}
