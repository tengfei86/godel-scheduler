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
	"context"
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"

	"github.com/kubewharf/godel-scheduler/pkg/binder/metrics"
	framework "github.com/kubewharf/godel-scheduler/pkg/framework/api"
	"github.com/kubewharf/godel-scheduler/pkg/util"
	podutil "github.com/kubewharf/godel-scheduler/pkg/util/pod"
)

// BindOutcome classifies the server-side state after a Bind call whose result
// is ambiguous (e.g. 409 Conflict or a lost response).
type BindOutcome int

const (
	// BindOutcomeSucceeded means the Pod is bound to the intended target node.
	BindOutcomeSucceeded BindOutcome = iota
	// BindOutcomeRetryable means the Pod is still unbound and a retry may succeed.
	BindOutcomeRetryable
	// BindOutcomeTerminal means retrying cannot succeed: the Pod is bound to a
	// different node, has been deleted, or has been re-created with a new UID.
	BindOutcomeTerminal
)

// VerifyBindOutcome inspects the latest server-side Pod after an ambiguous Bind
// error and decides whether the bind succeeded, should be retried, or must be
// treated as terminal. Callers must not interpret a 409 as success without
// this check: 409 may mean "bound to the target node", "bound to another
// node", "being deleted", or "UID mismatch".
func VerifyBindOutcome(client clientset.Interface, pod *v1.Pod, targetNode string) (BindOutcome, error) {
	if client == nil || pod == nil {
		return BindOutcomeTerminal, fmt.Errorf("client or pod is nil")
	}

	latestPod, err := client.CoreV1().Pods(pod.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return BindOutcomeTerminal, nil
		}
		return BindOutcomeRetryable, err
	}

	if latestPod.UID != pod.UID {
		return BindOutcomeTerminal, nil
	}
	if latestPod.Spec.NodeName == targetNode {
		return BindOutcomeSucceeded, nil
	}
	if latestPod.Spec.NodeName != "" {
		return BindOutcomeTerminal, nil
	}
	if latestPod.DeletionTimestamp != nil {
		return BindOutcomeTerminal, nil
	}
	return BindOutcomeRetryable, nil
}

// GetLatestPodForCleanup re-reads the Pod before a cleanup patch and reports
// whether the task is stale. A task must be dropped when the Pod no longer
// exists, has been re-created (UID mismatch), is already bound, is being
// deleted, or (when schedulerName is non-empty) is no longer assigned to this
// Scheduler. Transient Get errors are returned so callers can retry the task.
func GetLatestPodForCleanup(client clientset.Interface, pod *v1.Pod, schedulerName string) (*v1.Pod, bool, error) {
	if client == nil || pod == nil {
		return nil, true, nil
	}

	latestPod, err := client.CoreV1().Pods(pod.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, true, nil
		}
		return nil, false, err
	}

	if latestPod.UID != pod.UID {
		return latestPod, true, nil
	}
	if latestPod.Spec.NodeName != "" {
		return latestPod, true, nil
	}
	if latestPod.DeletionTimestamp != nil {
		return latestPod, true, nil
	}
	if schedulerName != "" && latestPod.Annotations[podutil.SchedulerAnnotationKey] != schedulerName {
		return latestPod, true, nil
	}
	return latestPod, false, nil
}

// cleanupSchedulingAnnotations removes all scheduling-decision annotations
// from the given Pod copy. This is a shared helper used by both the original
// CleanupPodAnnotations and the enhanced CleanupPodAnnotationsWithRetryCount.
func cleanupSchedulingAnnotations(podCopy *v1.Pod) {
	delete(podCopy.Annotations, podutil.AssumedNodeAnnotationKey)
	delete(podCopy.Annotations, podutil.AssumedCrossNodeAnnotationKey)
	delete(podCopy.Annotations, podutil.NominatedNodeAnnotationKey)
	// NOTE: FailedSchedulersAnnotationKey is intentionally preserved across
	// cleanup calls so the Dispatcher can accumulate failure history and
	// exclude all failed instances (Layer 3 fallback). Callers append the
	// current scheduler after this cleanup runs.
	delete(podCopy.Annotations, podutil.MicroTopologyKey)
	delete(podCopy.Annotations, podutil.MovementNameKey)
	delete(podCopy.Annotations, podutil.MatchedReservationPlaceholderKey)
}

// CleanupPodAnnotations resets all scheduling-decision annotations and sets
// the Pod state back to Dispatched so that the same Scheduler can re-schedule it.
// This preserves the original behaviour before the embedded-Binder enhancement.
func CleanupPodAnnotations(client clientset.Interface, pod *v1.Pod) error {
	podCopy := pod.DeepCopy()
	if podCopy.Annotations == nil {
		podCopy.Annotations = map[string]string{}
	}

	cleanupSchedulingAnnotations(podCopy)

	// reset pod state to dispatched
	podCopy.Annotations[podutil.PodStateAnnotationKey] = string(podutil.PodDispatched)

	startTime := time.Now()
	err := util.PatchPod(client, pod, podCopy)
	if err != nil {
		metrics.PodOperatingLatencyObserve(framework.ExtractPodProperty(pod), metrics.FailureResult, metrics.PatchPod, metrics.SinceInSeconds(startTime))
		return err
	}
	metrics.PodOperatingLatencyObserve(framework.ExtractPodProperty(pod), metrics.SuccessResult, metrics.PatchPod, metrics.SinceInSeconds(startTime))
	return nil
}

// CleanupPodAnnotationsForceDispatch is the Layer 3 fast-path used when the
// caller has already decided — outside of the retry-count logic — that the Pod
// must move to a different Scheduler. This is the Layer 0 → Pending arrow
// (fig 4-1): the target Node's partition ownership has drifted, so no amount
// of local retry can complete the bind. The Pod is unconditionally sent back
// to the Dispatcher.
//
// It clears the scheduling-decision annotations, appends the current
// Scheduler to failed-schedulers, resets PodState to Pending, and removes
// the scheduler-name annotation so the Dispatcher's Informer picks it up
// for re-dispatch.
func CleanupPodAnnotationsForceDispatch(client clientset.Interface, pod *v1.Pod, schedulerName string) error {
	podCopy := pod.DeepCopy()
	if podCopy.Annotations == nil {
		podCopy.Annotations = map[string]string{}
	}

	cleanupSchedulingAnnotations(podCopy)

	metrics.ObserveDispatcherFallback(schedulerName)
	failedSchedulers := podCopy.Annotations[podutil.FailedSchedulersAnnotationKey]
	if failedSchedulers == "" {
		failedSchedulers = schedulerName
	} else {
		failedSchedulers = failedSchedulers + "," + schedulerName
	}
	podCopy.Annotations[podutil.FailedSchedulersAnnotationKey] = failedSchedulers
	podCopy.Annotations[podutil.PodStateAnnotationKey] = string(podutil.PodPending)
	delete(podCopy.Annotations, podutil.SchedulerAnnotationKey)

	startTime := time.Now()
	err := util.PatchPod(client, pod, podCopy)
	if err != nil {
		metrics.PodOperatingLatencyObserve(framework.ExtractPodProperty(pod), metrics.FailureResult, metrics.PatchPod, metrics.SinceInSeconds(startTime))
		return err
	}
	metrics.PodOperatingLatencyObserve(framework.ExtractPodProperty(pod), metrics.SuccessResult, metrics.PatchPod, metrics.SinceInSeconds(startTime))
	return nil
}

// CleanupPodAnnotationsWithRetryCount behaves like CleanupPodAnnotations but
// checks the cumulative bind-failure count (stored in the Pod's annotations)
// against maxLocalRetries. When the threshold is reached or exceeded, the Pod
// is dispatched back to the Dispatcher (state = Pending, Scheduler annotation
// removed) so that it can be re-assigned to a different Scheduler. Otherwise
// the Pod is sent back to the same Scheduler (state = Dispatched).
//
// A maxLocalRetries value of 0 disables the Dispatcher fallback and always
// returns the Pod to the same Scheduler.
func CleanupPodAnnotationsWithRetryCount(client clientset.Interface, pod *v1.Pod, schedulerName string, maxLocalRetries int) error {
	podCopy := pod.DeepCopy()
	if podCopy.Annotations == nil {
		podCopy.Annotations = map[string]string{}
	}

	cleanupSchedulingAnnotations(podCopy)

	if ShouldDispatchToAnotherScheduler(podCopy, maxLocalRetries) {
		// Exceeded local retries – dispatch back to Dispatcher.
		metrics.ObserveDispatcherFallback(schedulerName)
		// Record the current scheduler in the failed-schedulers list.
		failedSchedulers := podCopy.Annotations[podutil.FailedSchedulersAnnotationKey]
		if failedSchedulers == "" {
			failedSchedulers = schedulerName
		} else {
			failedSchedulers = failedSchedulers + "," + schedulerName
		}
		podCopy.Annotations[podutil.FailedSchedulersAnnotationKey] = failedSchedulers
		podCopy.Annotations[podutil.PodStateAnnotationKey] = string(podutil.PodPending)
		delete(podCopy.Annotations, podutil.SchedulerAnnotationKey)
	} else {
		// Still within retry budget – return to same Scheduler.
		podCopy.Annotations[podutil.PodStateAnnotationKey] = string(podutil.PodDispatched)
	}

	startTime := time.Now()
	err := util.PatchPod(client, pod, podCopy)
	if err != nil {
		metrics.PodOperatingLatencyObserve(framework.ExtractPodProperty(pod), metrics.FailureResult, metrics.PatchPod, metrics.SinceInSeconds(startTime))
		return err
	}
	metrics.PodOperatingLatencyObserve(framework.ExtractPodProperty(pod), metrics.SuccessResult, metrics.PatchPod, metrics.SinceInSeconds(startTime))
	return nil
}
