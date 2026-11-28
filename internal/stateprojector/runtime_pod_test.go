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
		ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Namespace: runtimeNamespace, Labels: map[string]string{runtimePodLabel: runtimePodValue}},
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

func TestRuntimeTrackerState(t *testing.T) {
	started := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	check := func(r *runtimeTracker, wantStatus runtimeStatus, wantStarted time.Time) {
		t.Helper()
		status, got := r.state()
		if status != wantStatus || !got.Equal(wantStarted) {
			t.Errorf("state() = %s %s, want %s %s", status, got, wantStatus, wantStarted)
		}
	}

	r := newRuntimeTracker("node-1")
	r.upsert(runtimePodOn("a", "node-1", started))
	check(r, runtimeUnknown, time.Time{}) // the pod watch has not synced
	r.markSynced()
	check(r, runtimeUp, started)

	// Pods on other nodes, in other namespaces or with other labels do not count.
	r.upsert(runtimePodOn("b", "node-2", started.Add(time.Hour)))
	elsewhere := runtimePodOn("c", "node-1", started.Add(time.Hour))
	elsewhere.Namespace = "default"
	r.upsert(elsewhere)
	other := runtimePodOn("d", "node-1", started.Add(time.Hour))
	other.Labels = map[string]string{"app": "something-else"}
	r.upsert(other)
	check(r, runtimeUp, started)

	// A replacement. The old pod terminates while its ukpd still runs
	// through the grace period, then ukpd exits, the pod goes, and the new
	// pod's ukpd starts.
	terminating := runtimePodOn("a", "node-1", started)
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	r.upsert(terminating)
	check(r, runtimeUp, started)
	exited := runtimePodOn("a", "node-1", time.Time{})
	exited.DeletionTimestamp = &now
	r.upsert(exited)
	check(r, runtimeDown, time.Time{})
	r.delete(exited)
	check(r, runtimeDown, time.Time{}) // no pod at all
	r.upsert(runtimePodOn("e", "node-1", time.Time{}))
	check(r, runtimeDown, time.Time{}) // ukpd not running yet
	r.upsert(runtimePodOn("e", "node-1", started.Add(2*time.Hour)))
	check(r, runtimeUp, started.Add(2*time.Hour))

	// Two running ukpds cannot be told apart.
	r.upsert(runtimePodOn("f", "node-1", started.Add(3*time.Hour)))
	check(r, runtimeUnknown, time.Time{})
}

func TestRuntimeTrackerWithoutNodeNameKnowsNothing(t *testing.T) {
	r := newRuntimeTracker("")
	r.upsert(runtimePodOn("a", "node-1", time.Now()))
	r.markSynced()
	if status, _ := r.state(); status != runtimeUnknown {
		t.Errorf("state() = %s without a node name, want unknown", status)
	}
}

func TestParseLabel(t *testing.T) {
	for in, want := range map[string]string{
		"app=ukp-runtime":    "app/ukp-runtime",
		" app = ukp-runtime": "app/ukp-runtime",
		"app=":               "error",
		"=ukp-runtime":       "error",
		"app":                "error",
		"":                   "error",
	} {
		key, value, err := parseLabel(in)
		got := key + "/" + value
		if err != nil {
			got = "error"
		}
		if got != want {
			t.Errorf("parseLabel(%q) = %s, want %s", in, got, want)
		}
	}
}
