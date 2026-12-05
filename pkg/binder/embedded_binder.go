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

package binder

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	godelclient "github.com/kubewharf/godel-scheduler-api/pkg/client/clientset/versioned"
	bindermetrics "github.com/kubewharf/godel-scheduler/pkg/binder/metrics"
	binderutils "github.com/kubewharf/godel-scheduler/pkg/binder/utils"
	frameworkapi "github.com/kubewharf/godel-scheduler/pkg/framework/api"
	godelcache "github.com/kubewharf/godel-scheduler/pkg/scheduler/cache"
	godelutil "github.com/kubewharf/godel-scheduler/pkg/util"
	podutil "github.com/kubewharf/godel-scheduler/pkg/util/pod"
)

// EmbeddedBinder implements BinderInterface for cases where the Binder is
// co-located within the Scheduler process. It shares the Scheduler's cache
// (via CacheAdapter) and binds Pods directly through the API server, avoiding
// the Informer-based communication channel used by the standalone Binder.
type EmbeddedBinder struct {
	client    clientset.Interface
	crdClient godelclient.Interface

	schedulerCache godelcache.SchedulerCache
	cacheAdapter   *CacheAdapter

	nodeValidator *NodeValidator
	reconciler    *BinderTasksReconciler

	schedulerName string
	config        *EmbeddedBinderConfig

	running atomic.Bool
	cancel  context.CancelFunc
}

// Ensure EmbeddedBinder implements BinderInterface at compile time.
var _ BinderInterface = &EmbeddedBinder{}

// NewEmbeddedBinder creates a new EmbeddedBinder. It panics if schedulerCache
// is nil. The config parameter may be nil, in which case defaults are used.
// nodeGetter may be nil to disable node-ownership validation (not recommended
// in production).
func NewEmbeddedBinder(
	client clientset.Interface,
	crdClient godelclient.Interface,
	schedulerCache godelcache.SchedulerCache,
	schedulerName string,
	config *EmbeddedBinderConfig,
	nodeGetter NodeGetter,
) *EmbeddedBinder {
	if schedulerCache == nil {
		panic("schedulerCache must not be nil for EmbeddedBinder")
	}
	if config == nil {
		config = DefaultEmbeddedBinderConfig()
	}

	var nv *NodeValidator
	if nodeGetter != nil {
		nv = NewNodeValidator(schedulerName, nodeGetter)
	}

	return &EmbeddedBinder{
		client:         client,
		crdClient:      crdClient,
		schedulerCache: schedulerCache,
		cacheAdapter:   NewCacheAdapter(schedulerCache),
		nodeValidator:  nv,
		schedulerName:  schedulerName,
		config:         config,
	}
}

// Start initialises the EmbeddedBinder. After Start returns, BindUnit may be
// called. Calling Start on an already-running binder returns an error.
func (eb *EmbeddedBinder) Start(ctx context.Context) error {
	if !eb.running.CompareAndSwap(false, true) {
		return fmt.Errorf("embedded binder is already running")
	}
	_, cancel := context.WithCancel(ctx)
	eb.cancel = cancel
	// Create a fresh reconciler on each Start so that a restart after Stop
	// gets a new stop channel (the previous one was closed by Stop).
	eb.reconciler = NewBinderTaskReconcilerWithRetry(eb.client, eb.schedulerName, eb.config.MaxLocalRetries)
	eb.reconciler.Run()
	klog.V(2).InfoS("Embedded Binder started", "scheduler", eb.schedulerName)
	return nil
}

// Stop gracefully shuts down the EmbeddedBinder. It is safe to call Stop
// multiple times.
func (eb *EmbeddedBinder) Stop() {
	if eb.running.CompareAndSwap(true, false) {
		if eb.reconciler != nil {
			eb.reconciler.Close()
		}
		if eb.cancel != nil {
			eb.cancel()
		}
		klog.V(2).InfoS("Embedded Binder stopped", "scheduler", eb.schedulerName)
	}
}

// BindUnit executes the bind pipeline for a single scheduling unit.
// In the embedded model, the Scheduler has already performed the full
// scheduling decision (filtering, scoring, reserving). The EmbeddedBinder
// is responsible for:
//  1. Validating the request
//  2. Validating node ownership (preventing stale binds during reshuffle)
//  3. Binding each Pod to its target node via the API server
//  4. Finishing the reservation in the shared cache
//  5. Handling failures (incrementing retry count, cleaning up)
func (eb *EmbeddedBinder) BindUnit(ctx context.Context, req *BindRequest) (*BindResult, error) {
	if !eb.running.Load() {
		return nil, ErrBinderNotRunning
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Track inflight BindUnit calls for concurrency visibility.
	bindermetrics.IncEmbeddedBindInflight(eb.schedulerName)
	defer bindermetrics.DecEmbeddedBindInflight(eb.schedulerName)

	unitStart := time.Now()

	// Validate that every target node still belongs to this Scheduler's partition.
	// During node reshuffles the node may have been reassigned, which would
	// cause a stale bind.
	if eb.nodeValidator != nil {
		for _, nodeName := range req.UniqueNodeNames() {
			if err := eb.nodeValidator.Validate(nodeName); err != nil {
				klog.V(2).InfoS("Node validation failed, rejecting bind request",
					"scheduler", eb.schedulerName,
					"node", nodeName,
					"err", err)
				bindermetrics.ObserveNodeValidationFailure(eb.schedulerName, "ownership")
				bindermetrics.ObserveEmbeddedBind(eb.schedulerName, bindermetrics.FailureResult, time.Since(unitStart).Seconds())

				// Layer 0 → Layer 3 fast path (fig 4-1: L0_Fail → Pending).
				// The target Node's partition ownership has drifted; no amount
				// of local retry can recover this bind. Force-dispatch every
				// pod in the unit back to the Dispatcher immediately, appending
				// this scheduler to failed-schedulers so it is not re-routed here.
				//
				// CRITICAL: also ForgetPod from the local scheduler cache. Otherwise
				// the assumed reservation persists in cache and when Dispatcher
				// re-routes the pod back to this instance, unit_framework's
				// skipPodSchedule detects the cached pod and skips scheduling
				// forever (pod is stuck in state=Pending with no scheduling loop).
				for _, qpi := range req.Pods {
					if qpi == nil || qpi.Pod == nil {
						continue
					}
					if eb.cacheAdapter != nil {
						// PodStore.ForgetPod compares the pod's assumed-node
						// annotation against the cached copy and crashes the
						// process on mismatch. Recreate the annotation from
						// req.NodeNames so the lookup matches.
						podCopy := qpi.Pod.DeepCopy()
						if podCopy.Annotations == nil {
							podCopy.Annotations = map[string]string{}
						}
						if nodeName := req.NodeNameFor(qpi.Pod.UID); nodeName != "" {
							podCopy.Annotations[podutil.AssumedNodeAnnotationKey] = nodeName
						}
						podInfo := frameworkapi.MakeCachePodInfoWrapper().Pod(podCopy).Obj()
						if forgetErr := eb.cacheAdapter.ForgetPod(podInfo); forgetErr != nil {
							klog.V(3).InfoS("Failed to forget pod from cache after Layer 0 failure",
								"scheduler", eb.schedulerName,
								"pod", klog.KObj(qpi.Pod),
								"err", forgetErr)
						}
					}
					latestPod, skip, getErr := binderutils.GetLatestPodForCleanup(eb.client, qpi.Pod, eb.schedulerName)
					if getErr != nil {
						klog.V(3).InfoS("Failed to get latest pod before force-dispatch cleanup",
							"scheduler", eb.schedulerName,
							"pod", klog.KObj(qpi.Pod),
							"err", getErr)
					} else if !skip {
						if fdErr := binderutils.CleanupPodAnnotationsForceDispatch(eb.client, latestPod, eb.schedulerName); fdErr != nil {
							klog.V(3).InfoS("Failed to force-dispatch pod after Layer 0 failure",
								"scheduler", eb.schedulerName,
								"pod", klog.KObj(latestPod),
								"err", fdErr)
						}
					}
				}

				return nil, fmt.Errorf("node validation failed for %q: %w", nodeName, err)
			}
		}
	}

	bindTimeout := eb.config.BindTimeout
	if bindTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, bindTimeout)
		defer cancel()
	}

	result := &BindResult{
		FailedPods: make(map[types.UID]error),
	}

	for _, qpi := range req.Pods {
		pod := qpi.Pod
		if pod == nil {
			continue
		}

		select {
		case <-ctx.Done():
			// Timeout – mark all remaining pods as failed.
			result.FailedPods[pod.UID] = ctx.Err()
			bindermetrics.ObserveEmbeddedBindPod(eb.schedulerName, bindermetrics.FailureResult, 0)
			continue
		default:
		}

		targetNode := req.NodeNameFor(pod.UID)
		podStart := time.Now()
		err := eb.bindPodToNode(ctx, pod, targetNode)
		podDuration := time.Since(podStart).Seconds()
		if err != nil {
			klog.V(3).InfoS("Failed to bind pod in embedded binder",
				"scheduler", eb.schedulerName,
				"pod", klog.KObj(pod),
				"node", targetNode,
				"err", err)

			result.FailedPods[pod.UID] = err
			bindermetrics.ObserveEmbeddedBindPod(eb.schedulerName, bindermetrics.FailureResult, podDuration)

			// Snapshot before mutation so PatchPod can compute the delta.
			originalPod := pod.DeepCopy()

			// Increment bind failure count for retry tracking.
			binderutils.IncrementBindFailureCount(pod)
			binderutils.SetLastBindFailureReason(pod, err.Error())

			// Persist the bumped bind-failure-count to etcd. The Layer 2 Reconciler
			// (BinderTasksReconciler) fetches the latest Pod from apiserver / lister
			// before evaluating ShouldDispatchToAnotherScheduler, so the counter must
			// be observable via etcd — not just held in this in-memory copy — for the
			// Layer 3 dispatcher fallback to trigger at MaxLocalRetries.
			if patchErr := godelutil.PatchPod(eb.client, originalPod, pod); patchErr != nil {
				klog.V(3).InfoS("Failed to persist bind-failure-count annotation",
					"scheduler", eb.schedulerName,
					"pod", klog.KObj(pod),
					"err", patchErr)
			}

			// Feed the failed task into the Layer 2 async reconciler.
			// All L1 failures — whether MaxBindRetries were exhausted (transient
			// errors kept coming) or an early non-retriable error short-circuited
			// L1 on attempt 0 — flow into L2 so their cumulative failure count
			// contributes uniformly to the Layer 3 dispatcher-fallback threshold
			// (MaxLocalRetries). ErrBindRetriesExhausted is still wrapped by
			// bindPodToNode when the loop ran to exhaustion; callers/tests can
			// use errors.Is(err, ErrBindRetriesExhausted) to distinguish the two
			// sub-cases for observability, but the wiring into L2 does not
			// depend on it.
			if eb.reconciler != nil {
				eb.reconciler.AddFailedTask(&APICallFailedTask{
					reason: RejectFailed,
					qpi:    qpi,
				})
			}
		} else {
			result.SuccessfulPods = append(result.SuccessfulPods, pod.UID)
			bindermetrics.ObserveEmbeddedBindPod(eb.schedulerName, bindermetrics.SuccessResult, podDuration)

			// Record E2E latency metrics (parity with standalone Binder path in godel_binder.go).
			// This populates eno_pod_e2e_duration_seconds and binder_e2e_duration_seconds
			// so that ENO deployments emit the same set of metrics as the standalone Binder.
			bindermetrics.ObservePodBinderE2ELatency(qpi)
			bindermetrics.ObservePodEnoE2E(qpi)

			// Mark reservation as complete in shared cache.
			if finishErr := eb.schedulerCache.FinishReserving(pod); finishErr != nil {
				klog.V(3).InfoS("Failed to finish reserving after successful bind",
					"scheduler", eb.schedulerName,
					"pod", klog.KObj(pod),
					"err", finishErr)
			}

			klog.V(3).InfoS("Successfully bound pod via embedded binder",
				"scheduler", eb.schedulerName,
				"pod", klog.KObj(pod),
				"node", targetNode)
		}
	}

	// Record unit-level metrics.
	unitDuration := time.Since(unitStart).Seconds()
	if result.AllSucceeded() {
		bindermetrics.ObserveEmbeddedBind(eb.schedulerName, bindermetrics.SuccessResult, unitDuration)
	} else if result.AllFailed() {
		bindermetrics.ObserveEmbeddedBind(eb.schedulerName, bindermetrics.FailureResult, unitDuration)
	} else {
		bindermetrics.ObserveEmbeddedBind(eb.schedulerName, "partial_failure", unitDuration)
	}

	return result, nil
}

// bindPodToNode creates a Binding object for the Pod on the target node.
// It retries on conflict errors up to MaxBindRetries.
func (eb *EmbeddedBinder) bindPodToNode(ctx context.Context, pod *v1.Pod, nodeName string) error {
	binding := &v1.Binding{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: pod.Namespace,
			Name:      pod.Name,
			UID:       pod.UID,
		},
		Target: v1.ObjectReference{
			Kind: "Node",
			Name: nodeName,
		},
	}

	var lastErr error
	maxRetries := eb.config.MaxBindRetries
	if maxRetries <= 0 {
		maxRetries = 1
	}

	for attempt := 0; attempt < maxRetries; attempt++ {
		err := eb.client.CoreV1().Pods(binding.Namespace).Bind(ctx, binding, metav1.CreateOptions{})
		if err == nil {
			return nil
		}
		lastErr = err

		// A conflict or a lost response is ambiguous: the Pod may already be
		// bound to the target node, bound to another node, deleted, or still
		// unbound. Verify the server-side state before deciding to retry.
		outcome, verifyErr := binderutils.VerifyBindOutcome(eb.client, pod, nodeName)
		if verifyErr == nil {
			switch outcome {
			case binderutils.BindOutcomeSucceeded:
				return nil
			case binderutils.BindOutcomeTerminal:
				return fmt.Errorf("pod %s/%s is already bound or no longer valid: %w", pod.Namespace, pod.Name, err)
			}
		} else {
			klog.V(4).InfoS("Failed to verify bind outcome",
				"scheduler", eb.schedulerName, "pod", klog.KObj(pod),
				"node", nodeName, "err", verifyErr)
		}

		if errors.IsConflict(err) || errors.IsServerTimeout(err) || errors.IsTooManyRequests(err) {
			bindermetrics.ObserveEmbeddedBindRetry(eb.schedulerName)
			klog.V(4).InfoS("Transient error binding pod, will retry",
				"scheduler", eb.schedulerName,
				"pod", klog.KObj(pod),
				"attempt", attempt+1,
				"maxRetries", maxRetries,
				"err", err)

			// Brief backoff before retry.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
			}
			continue
		}

		// Non-retriable error – stop immediately.
		return err
	}

	// Retry budget exhausted: wrap the sentinel so callers can distinguish
	// "exhausted after N transient retries" (fig 4-1: L1_Retry → L2_Queue)
	// from "non-retriable error, immediate exit" (bypasses L2).
	return fmt.Errorf("failed to bind pod %s/%s after %d attempts (last error: %v): %w",
		pod.Namespace, pod.Name, maxRetries, lastErr, ErrBindRetriesExhausted)
}

// IsRunning returns true if the EmbeddedBinder has been started and not stopped.
func (eb *EmbeddedBinder) IsRunning() bool {
	return eb.running.Load()
}

// Config returns the binder's configuration. Primarily for testing.
func (eb *EmbeddedBinder) Config() *EmbeddedBinderConfig {
	return eb.config
}

// SchedulerName returns the name of the associated Scheduler.
func (eb *EmbeddedBinder) SchedulerName() string {
	return eb.schedulerName
}
