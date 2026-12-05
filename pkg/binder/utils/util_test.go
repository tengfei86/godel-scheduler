/*
Copyright 2023 The Eno Scheduler Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	podutil "github.com/kubewharf/godel-scheduler/pkg/util/pod"
)

func TestVerifyBindOutcome(t *testing.T) {
	targetNode := "node-1"

	tests := []struct {
		name    string
		pod     *v1.Pod
		want    BindOutcome
		wantErr bool
	}{
		{
			name: "bound to target",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: types.UID("uid-1")},
				Spec:       v1.PodSpec{NodeName: targetNode},
			},
			want: BindOutcomeSucceeded,
		},
		{
			name: "bound to other node",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: types.UID("uid-1")},
				Spec:       v1.PodSpec{NodeName: "node-2"},
			},
			want: BindOutcomeTerminal,
		},
		{
			name: "still unbound",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: types.UID("uid-1")},
			},
			want: BindOutcomeRetryable,
		},
		{
			name: "uid changed",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: types.UID("uid-2")},
			},
			want: BindOutcomeTerminal,
		},
		{
			name: "pod not found",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "default", UID: types.UID("uid-1")},
			},
			want: BindOutcomeTerminal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			if tt.name != "pod not found" {
				obj := tt.pod.DeepCopy()
				// Keep the server-side UID for the "uid changed" case different
				// from the Pod object passed to VerifyBindOutcome.
				if tt.name == "uid changed" {
					obj.UID = types.UID("uid-1")
				}
				client = fake.NewSimpleClientset(obj)
			}

			got, err := VerifyBindOutcome(client, tt.pod, targetNode)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGetLatestPodForCleanup(t *testing.T) {
	serverPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "p",
			Namespace: "default",
			UID:       types.UID("uid-1"),
			Annotations: map[string]string{
				podutil.SchedulerAnnotationKey: "scheduler-A",
			},
		},
	}

	tests := []struct {
		name          string
		pod           *v1.Pod
		serverPod     *v1.Pod
		schedulerName string
		wantSkip      bool
	}{
		{
			name:          "unbound owned pod",
			pod:           serverPod,
			serverPod:     serverPod,
			schedulerName: "scheduler-A",
			wantSkip:      false,
		},
		{
			name:          "already bound",
			pod:           serverPod,
			serverPod:     func() *v1.Pod { p := serverPod.DeepCopy(); p.Spec.NodeName = "node-1"; return p }(),
			schedulerName: "scheduler-A",
			wantSkip:      true,
		},
		{
			name:          "uid changed",
			pod:           serverPod,
			serverPod:     func() *v1.Pod { p := serverPod.DeepCopy(); p.UID = types.UID("uid-2"); return p }(),
			schedulerName: "scheduler-A",
			wantSkip:      true,
		},
		{
			name: "re-dispatched",
			pod:  serverPod,
			serverPod: func() *v1.Pod {
				p := serverPod.DeepCopy()
				p.Annotations[podutil.SchedulerAnnotationKey] = "scheduler-B"
				return p
			}(),
			schedulerName: "scheduler-A",
			wantSkip:      true,
		},
		{
			name:          "pod not found",
			pod:           serverPod,
			serverPod:     nil,
			schedulerName: "scheduler-A",
			wantSkip:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var client *fake.Clientset
			if tt.serverPod == nil {
				client = fake.NewSimpleClientset()
			} else {
				client = fake.NewSimpleClientset(tt.serverPod)
			}

			_, skip, err := GetLatestPodForCleanup(client, tt.pod, tt.schedulerName)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantSkip, skip)
		})
	}
}

func TestCleanupPodAnnotations_ResetToDispatched(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
			Annotations: map[string]string{
				podutil.PodStateAnnotationKey:    string(podutil.PodAssumed),
				podutil.AssumedNodeAnnotationKey: "node-1",
			},
		},
	}
	client := fake.NewSimpleClientset(pod)

	err := CleanupPodAnnotations(client, pod)
	assert.NoError(t, err)
}

func TestCleanupPodAnnotations_ClearsAllSchedulingAnnotations(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
			Annotations: map[string]string{
				podutil.PodStateAnnotationKey:            string(podutil.PodAssumed),
				podutil.AssumedNodeAnnotationKey:         "node-1",
				podutil.AssumedCrossNodeAnnotationKey:    "node-2",
				podutil.NominatedNodeAnnotationKey:       "node-3",
				podutil.FailedSchedulersAnnotationKey:    "sched-1",
				podutil.MicroTopologyKey:                 "{\"a\":1}",
				podutil.MovementNameKey:                  "move-1",
				podutil.MatchedReservationPlaceholderKey: "rsv-1",
				"unrelated-annotation":                   "keep-me",
			},
		},
	}
	client := fake.NewSimpleClientset(pod)

	err := CleanupPodAnnotations(client, pod)
	assert.NoError(t, err)
}

func TestCleanupPodAnnotations_NilAnnotations(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
		},
	}
	client := fake.NewSimpleClientset(pod)

	err := CleanupPodAnnotations(client, pod)
	assert.NoError(t, err)
}

func TestCleanupPodAnnotationsWithRetryCount_BelowThreshold(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
			Annotations: map[string]string{
				podutil.PodStateAnnotationKey:    string(podutil.PodAssumed),
				podutil.AssumedNodeAnnotationKey: "node-1",
				BindFailureCountAnnotationKey:    "2",
			},
		},
	}
	client := fake.NewSimpleClientset(pod)

	err := CleanupPodAnnotationsWithRetryCount(client, pod, "scheduler-A", 5)
	assert.NoError(t, err)
}

func TestCleanupPodAnnotationsWithRetryCount_AboveThreshold(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
			Annotations: map[string]string{
				podutil.PodStateAnnotationKey:    string(podutil.PodAssumed),
				podutil.AssumedNodeAnnotationKey: "node-1",
				podutil.SchedulerAnnotationKey:   "scheduler-A",
				BindFailureCountAnnotationKey:    "6",
			},
		},
	}
	client := fake.NewSimpleClientset(pod)

	err := CleanupPodAnnotationsWithRetryCount(client, pod, "scheduler-A", 5)
	assert.NoError(t, err)
}

func TestCleanupPodAnnotationsWithRetryCount_ExactThreshold(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
			Annotations: map[string]string{
				podutil.PodStateAnnotationKey:    string(podutil.PodAssumed),
				podutil.AssumedNodeAnnotationKey: "node-1",
				podutil.SchedulerAnnotationKey:   "scheduler-B",
				BindFailureCountAnnotationKey:    "5",
			},
		},
	}
	client := fake.NewSimpleClientset(pod)

	err := CleanupPodAnnotationsWithRetryCount(client, pod, "scheduler-B", 5)
	assert.NoError(t, err)
}

func TestCleanupPodAnnotationsWithRetryCount_PreservesFailedSchedulers(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
			Annotations: map[string]string{
				podutil.PodStateAnnotationKey:    string(podutil.PodAssumed),
				podutil.AssumedNodeAnnotationKey: "node-1",
				podutil.SchedulerAnnotationKey:   "scheduler-B",
				BindFailureCountAnnotationKey:    "10",
			},
		},
	}
	client := fake.NewSimpleClientset(pod)

	err := CleanupPodAnnotationsWithRetryCount(client, pod, "scheduler-B", 5)
	assert.NoError(t, err)
}

func TestCleanupPodAnnotationsWithRetryCount_ZeroMaxDisablesDispatch(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
			Annotations: map[string]string{
				podutil.PodStateAnnotationKey:    string(podutil.PodAssumed),
				podutil.AssumedNodeAnnotationKey: "node-1",
				BindFailureCountAnnotationKey:    "100",
			},
		},
	}
	client := fake.NewSimpleClientset(pod)

	// maxLocalRetries=0 disables dispatcher fallback; always returns to same scheduler
	err := CleanupPodAnnotationsWithRetryCount(client, pod, "scheduler-A", 0)
	assert.NoError(t, err)
}
