package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	machineconfigurationv1 "github.com/openshift/api/machineconfiguration/v1"
	"go.uber.org/multierr"
	"golang.org/x/exp/maps"
	"golang.org/x/exp/slices"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	managedupgradev1beta1 "github.com/appuio/openshift-upgrade-controller/api/v1beta1"
	"github.com/appuio/openshift-upgrade-controller/controllers/state"
	"github.com/appuio/openshift-upgrade-controller/pkg/clusterversion"
	"github.com/appuio/openshift-upgrade-controller/pkg/healthcheck"
)

// UpgradeJobReconciler reconciles a UpgradeJob object
type UpgradeJobReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	Clock Clock

	ManagedUpstreamClusterVersionName string
}

var JobLockAnnotation = managedupgradev1beta1.GroupVersion.Group + "/upgrade-job"

const (
	UpgradeJobHookJobTrackerFinalizer = "upgradejobs.managedupgrade.appuio.io/hook-job-tracker"

	hookJobTrackingLabelUpgradeJobHook = "upgradejobs.managedupgrade.appuio.io/upgradejobhook"
	hookJobTrackingLabelUpgradeJob     = "upgradejobs.managedupgrade.appuio.io/upgradejobk"
	hookJobTrackingLabelEvent          = "upgradejobs.managedupgrade.appuio.io/event"
	hookJobTrackingLabelTrackingKey    = "upgradejobs.managedupgrade.appuio.io/tracking-key"

	noTrackingKey = ""
)

const (
	StateCreated         = "Created"
	StateStarted         = "Started"
	StatePreHealthCheck  = "PreHealthCheck"
	StateUpgrading       = "Upgrading"
	StatePostHealthCheck = "PostHealthCheck"
	StateSucceeded       = "Succeeded"
	StateFailed          = "Failed"
)

var (
	stateMachine = must(stateBuilder.Build())
	stateBuilder = new(state.Builder[managedupgradev1beta1.UpgradeJob, ctrl.Result]).
			AddState(StateCreated,
			func(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) (string, ctrl.Result, error) {
				return "", ctrl.Result{}, nil
			}).
		AddTransition(StateCreated, StateStarted, func(cond *[]metav1.Condition) error {
			apimeta.SetStatusCondition(cond, metav1.Condition{
				Type:    managedupgradev1beta1.UpgradeJobConditionStarted,
				Status:  metav1.ConditionTrue,
				Reason:  managedupgradev1beta1.UpgradeJobReasonStarted,
				Message: fmt.Sprintf("Upgrade started at %s", time.Now().Format(time.RFC3339)),
			})
			return nil
		}).
		AddState(StateStarted,
			func(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) (string, ctrl.Result, error) {
				return "", ctrl.Result{}, nil
			},
			state.MatchCondition{Type: managedupgradev1beta1.UpgradeJobConditionStarted, Status: metav1.ConditionTrue},
		).
		AddState(StatePreHealthCheck,
			func(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) (string, ctrl.Result, error) {
				return "", ctrl.Result{}, nil
			},
			state.MatchCondition{Type: managedupgradev1beta1.UpgradeJobConditionPreHealthCheckDone, Status: metav1.ConditionTrue},
		).
		AddState(StateUpgrading,
			func(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) (string, ctrl.Result, error) {
				return "", ctrl.Result{}, nil
			},
			state.MatchCondition{Type: managedupgradev1beta1.UpgradeJobConditionPreHealthCheckDone, Status: metav1.ConditionTrue},
		).
		AddState(StatePostHealthCheck,
			func(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) (string, ctrl.Result, error) {
				return "", ctrl.Result{}, nil
			},
			state.MatchCondition{Type: managedupgradev1beta1.UpgradeJobConditionUpgradeCompleted, Status: metav1.ConditionTrue},
		).
		AddState(StateSucceeded,
			func(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) (string, ctrl.Result, error) {
				return "", ctrl.Result{}, nil
			},
			state.MatchCondition{Type: managedupgradev1beta1.UpgradeJobConditionSucceeded, Status: metav1.ConditionTrue},
			state.MatchCondition{Type: managedupgradev1beta1.UpgradeJobConditionFailed, Status: metav1.ConditionFalse},
		).
		AddState(StateFailed,
			func(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) (string, ctrl.Result, error) {
				return "", ctrl.Result{}, nil
			},
			state.MatchCondition{Type: managedupgradev1beta1.UpgradeJobConditionSucceeded, Status: metav1.ConditionFalse},
			state.MatchCondition{Type: managedupgradev1beta1.UpgradeJobConditionFailed, Status: metav1.ConditionTrue},
		)
)

//+kubebuilder:rbac:groups=config.openshift.io,resources=clusterversions,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=machineconfiguration.openshift.io,resources=machineconfigpools,verbs=get;list;watch;update;patch

//+kubebuilder:rbac:groups=managedupgrade.appuio.io,resources=upgradejobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=managedupgrade.appuio.io,resources=upgradejobs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=managedupgrade.appuio.io,resources=upgradejobs/finalizers,verbs=update

//+kubebuilder:rbac:groups=managedupgrade.appuio.io,resources=upgradejobhooks,verbs=get;list;watch
//+kubebuilder:rbac:groups=managedupgrade.appuio.io,resources=upgradejobhooks/status,verbs=get;update;patch

//+kubebuilder:rbac:groups=managedupgrade.appuio.io,resources=upgradesuspensionwindows,verbs=get;list;watch
//+kubebuilder:rbac:groups=managedupgrade.appuio.io,resources=upgradesuspensionwindows/status,verbs=get

//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=batch,resources=jobs/finalizers,verbs=update

// Reconcile reconciles a UpgradeJob object and starts the upgrade if necessary.
func (r *UpgradeJobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	l := log.FromContext(ctx).WithName("UpgradeJobReconciler.Reconcile")
	l.Info("Reconciling UpgradeJob")

	if err := r.trackHookJobs(ctx, req); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to track hook jobs: %w", err)
	}

	var uj managedupgradev1beta1.UpgradeJob
	if err := r.Get(ctx, req.NamespacedName, &uj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !uj.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	{
		c := slices.Clone(uj.Status.Conditions)
		res, err := stateMachine.Run(ctx, &c, uj)
		l.Info("State machine result", "state", res, "error", err)
	}

	sc := apimeta.FindStatusCondition(uj.Status.Conditions, managedupgradev1beta1.UpgradeJobConditionSucceeded)
	if sc != nil && sc.Status == metav1.ConditionTrue {
		// Ignore hooks status, they can't influence the upgrade anymore.
		// Don't execute hooks created after the job was finished.
		_, eserr := r.executeHooks(ctx, &uj, managedupgradev1beta1.EventSuccess, noTrackingKey, eventInfoWithReason(sc.Reason), sc.LastTransitionTime.Time)
		_, eferr := r.executeHooks(ctx, &uj, managedupgradev1beta1.EventFinish, noTrackingKey, eventInfoWithReason(sc.Reason), sc.LastTransitionTime.Time)
		return ctrl.Result{}, multierr.Combine(
			eserr,
			eferr,
			// Prevent pools that did not have any changes/updates from being paused indefinitely.
			r.cleanupMachineConfigPools(ctx, uj),
			r.cleanupLock(ctx, uj),
		)
	}
	fc := apimeta.FindStatusCondition(uj.Status.Conditions, managedupgradev1beta1.UpgradeJobConditionFailed)
	if fc != nil && fc.Status == metav1.ConditionTrue {
		// Ignore hooks status, they can't influence the upgrade anymore.
		// Don't execute hooks created after the job was finished.
		_, efaerr := r.executeHooks(ctx, &uj, managedupgradev1beta1.EventFailure, noTrackingKey, eventInfoWithReason(fc.Reason), fc.LastTransitionTime.Time)
		_, efierr := r.executeHooks(ctx, &uj, managedupgradev1beta1.EventFinish, noTrackingKey, eventInfoWithReason(fc.Reason), fc.LastTransitionTime.Time)
		return ctrl.Result{}, multierr.Combine(
			efaerr,
			efierr,
			r.pauseMachinePoolsOnFailure(ctx, uj),
			r.cleanupLock(ctx, uj),
		)
	}

	cont, err := r.executeHooks(ctx, &uj, managedupgradev1beta1.EventCreate, noTrackingKey, eventInfoWithReason(""), time.Time{})
	if err != nil {
		return ctrl.Result{}, err
	}
	if !cont {
		return ctrl.Result{}, nil
	}

	if apimeta.IsStatusConditionTrue(uj.Status.Conditions, managedupgradev1beta1.UpgradeJobConditionStarted) {
		return r.reconcileStartedJob(ctx, &uj)
	}

	now := r.Clock.Now()

	if now.After(uj.Spec.StartBefore.Time) {
		skipped, err := r.checkAndMarkSkipped(ctx, uj, now)
		if err != nil {
			return ctrl.Result{}, err
		}
		if skipped {
			return ctrl.Result{}, nil
		}

		r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
			Type:    managedupgradev1beta1.UpgradeJobConditionFailed,
			Status:  metav1.ConditionTrue,
			Reason:  managedupgradev1beta1.UpgradeJobReasonExpired,
			Message: fmt.Sprintf("Job could not be started before %s", uj.Spec.StartBefore.Format(time.RFC3339)),
		})

		return ctrl.Result{}, r.Status().Update(ctx, &uj)
	}

	if !now.Before(uj.Spec.StartAfter.Time) {
		skipped, err := r.checkAndMarkSkipped(ctx, uj, now)
		if err != nil {
			return ctrl.Result{}, err
		}
		if skipped {
			return ctrl.Result{}, nil
		}

		r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
			Type:    managedupgradev1beta1.UpgradeJobConditionStarted,
			Status:  metav1.ConditionTrue,
			Reason:  managedupgradev1beta1.UpgradeJobReasonStarted,
			Message: fmt.Sprintf("Upgrade started at %s", now.Format(time.RFC3339)),
		})

		return ctrl.Result{}, r.Status().Update(ctx, &uj)
	}

	return ctrl.Result{Requeue: true, RequeueAfter: uj.Spec.StartAfter.Time.Sub(now)}, nil
}

func (r *UpgradeJobReconciler) reconcileStartedJob(ctx context.Context, uj *managedupgradev1beta1.UpgradeJob) (ctrl.Result, error) {
	l := log.FromContext(ctx).WithName("UpgradeJobReconciler.reconcileStartedJob")

	if r.timeSinceStartAfter(uj) > uj.Spec.UpgradeTimeout.Duration {
		r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
			Type:    managedupgradev1beta1.UpgradeJobConditionFailed,
			Status:  metav1.ConditionTrue,
			Reason:  managedupgradev1beta1.UpgradeJobReasonTimedOut,
			Message: fmt.Sprintf("Upgrade timed out after %s", uj.Spec.UpgradeTimeout.Duration.String()),
		})
		return ctrl.Result{}, r.Status().Update(ctx, uj)
	}

	cont, err := r.executeHooks(ctx, uj, managedupgradev1beta1.EventStart, noTrackingKey, eventInfoWithReason(managedupgradev1beta1.UpgradeJobReasonStarted), time.Time{})
	if err != nil {
		return ctrl.Result{}, err
	}
	if !cont {
		return ctrl.Result{}, nil
	}

	var version configv1.ClusterVersion
	if err := r.Get(ctx, types.NamespacedName{
		Name: r.ManagedUpstreamClusterVersionName,
	}, &version); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get cluster version: %w", err)
	}

	// Lock the cluster version to prevent other upgrade jobs from starting
	if err := r.tryLockClusterVersion(ctx, &version, uj.Namespace+"/"+uj.Name); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to lock cluster version: %w", err)
	}

	cont, err = r.pauseUnpauseMachineConfigPools(ctx, uj)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to pause machine config pools: %w", err)
	}
	if !cont {
		return ctrl.Result{}, nil
	}

	ok, err := r.runHealthCheck(ctx, uj, version,
		uj.Spec.UpgradeJobConfig.PreUpgradeHealthChecks,
		managedupgradev1beta1.UpgradeJobConditionPreHealthCheckDone,
		managedupgradev1beta1.UpgradeJobReasonPreHealthCheckFailed)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to run pre-upgrade health checks: %w", err)
	}
	if !ok {
		return ctrl.Result{}, nil
	}

	if uj.Spec.DesiredVersion != nil {
		// Check if the desired version is already set
		if version.Spec.DesiredUpdate == nil || *version.Spec.DesiredUpdate != *uj.Spec.DesiredVersion {
			if uj.Spec.GetDesiredVersionCheckAvailability() &&
				clusterversion.FindAvailableUpdate(version, uj.Spec.DesiredVersion.Image, uj.Spec.DesiredVersion.Version) == nil {
				r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
					Type:    managedupgradev1beta1.UpgradeJobConditionFailed,
					Status:  metav1.ConditionTrue,
					Reason:  managedupgradev1beta1.UpgradeJobReasonUpgradeWithdrawn,
					Message: fmt.Sprintf("Upgrade became unavailable: %s", uj.Spec.DesiredVersion.Version),
				})
				return ctrl.Result{}, r.Status().Update(ctx, uj)
			}
			// Start the upgrade
			version.Spec.DesiredUpdate = uj.Spec.DesiredVersion
			if err := r.Update(ctx, &version); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update desired version in cluster version: %w", err)
			}
			return ctrl.Result{}, nil
		}

		// Check if the upgrade is done
		upgradedCon := apimeta.FindStatusCondition(uj.Status.Conditions, managedupgradev1beta1.UpgradeJobConditionUpgradeCompleted)
		if upgradedCon == nil {
			r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
				Type:    managedupgradev1beta1.UpgradeJobConditionUpgradeCompleted,
				Status:  metav1.ConditionFalse,
				Reason:  managedupgradev1beta1.UpgradeJobReasonInProgress,
				Message: "Upgrade in progress",
			})
			return ctrl.Result{}, r.Status().Update(ctx, uj)
		}
		if upgradedCon.Status != metav1.ConditionTrue {
			if !clusterversion.IsVersionUpgradeCompleted(version) {
				l.Info("Upgrade still in progress")
				return ctrl.Result{}, nil
			}

			mcpl := machineconfigurationv1.MachineConfigPoolList{}
			if err := r.List(ctx, &mcpl); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to list machine config pools: %w", err)
			}
			// We're not yet done with the upgrade, wait for the initial pools to finish updating before marking the upgrade as completed.
			// Paused pools are managed after the "Upgrade completed" event.
			paused, poolsUpdating := filterPaused(healthcheck.MachineConfigPoolsUpdating(mcpl))
			if len(poolsUpdating) > 0 {
				l.Info("Waiting for initial pool upgrade", "pools", poolsUpdating, "paused_pools", paused)
				return ctrl.Result{}, nil
			}

			r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
				Type:    managedupgradev1beta1.UpgradeJobConditionUpgradeCompleted,
				Status:  metav1.ConditionTrue,
				Reason:  managedupgradev1beta1.UpgradeJobReasonCompleted,
				Message: "Upgrade completed",
			})
			return ctrl.Result{}, r.Status().Update(ctx, uj)
		}
	}

	ok, err = r.runHealthCheck(ctx, uj, version,
		uj.Spec.UpgradeJobConfig.PostUpgradeHealthChecks,
		managedupgradev1beta1.UpgradeJobConditionPostHealthCheckDone,
		managedupgradev1beta1.UpgradeJobReasonPostHealthCheckFailed)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to run post-upgrade health checks: %w", err)
	}
	if !ok {
		return ctrl.Result{}, nil
	}

	cont, err = r.executeHooks(ctx, uj, managedupgradev1beta1.EventUpgradeComplete, noTrackingKey, eventInfoWithReason(managedupgradev1beta1.UpgradeJobReasonCompleted), time.Time{})
	if err != nil {
		return ctrl.Result{}, err
	}
	if !cont {
		return ctrl.Result{}, nil
	}

	mcpl := machineconfigurationv1.MachineConfigPoolList{}
	if err := r.List(ctx, &mcpl); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list machine config pools: %w", err)
	}
	paused, poolsUpdating := filterPaused(healthcheck.MachineConfigPoolsUpdating(mcpl))
	isUpdatingPools := len(poolsUpdating) > 0
	isPaused := len(paused) > 0 && !isUpdatingPools

	if r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
		Type:   managedupgradev1beta1.UpgradeJobConditionPaused,
		Status: boolToStatus(isPaused),
		Reason: managedupgradev1beta1.UpgradeJobReasonDelaySet,
	}) {
		return ctrl.Result{}, r.Status().Update(ctx, uj)
	}
	// If the upgrade is paused, we need to requeue at the next possible unpause time. We don't get an event when the pause is over.
	if isPaused {
		res := r.nextTimedReconcile(uj)
		l.Info("Machine config pools paused", "pools", paused, "requeueAfter", res.RequeueAfter)
		if res == (ctrl.Result{}) {
			// returning an error also requeues the reconcile (with a backoff delay), so the job should not get stuck
			return ctrl.Result{}, fmt.Errorf("job manages paused pools but no next reconcile time found")
		}
		return res, nil
	}
	if isUpdatingPools {
		l.Info("Machine config pools still updating", "pools", poolsUpdating)
		return ctrl.Result{}, nil
	}

	// Set the upgrade as successful
	r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
		Type:    managedupgradev1beta1.UpgradeJobConditionSucceeded,
		Status:  metav1.ConditionTrue,
		Reason:  managedupgradev1beta1.UpgradeJobReasonSucceeded,
		Message: "Upgrade succeeded",
	})
	if err := r.Status().Update(ctx, uj); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to set job as succeeded: %w", err)
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *UpgradeJobReconciler) SetupWithManager(mgr ctrl.Manager) error {
	jm := handler.EnqueueRequestsFromMapFunc(JobFromClusterVersionMapper(mgr.GetClient(), r.ManagedUpstreamClusterVersionName))
	return ctrl.NewControllerManagedBy(mgr).
		For(&managedupgradev1beta1.UpgradeJob{}).
		Watches(&configv1.ClusterVersion{}, jm).
		Watches(&machineconfigurationv1.MachineConfigPool{}, jm).
		Owns(&batchv1.Job{}).
		Complete(r)
}

// JobFromClusterVersionMapper returns the job locking the cluster version or nothing.
// The given object is ignored.
func JobFromClusterVersionMapper(c client.Reader, cvName string) handler.MapFunc {
	return func(ctx context.Context, _ client.Object) []reconcile.Request {
		l := log.FromContext(ctx).WithName("JobFromClusterVersionHandler")

		var version configv1.ClusterVersion
		if err := c.Get(ctx, types.NamespacedName{Name: cvName}, &version); err != nil {
			l.Error(err, "failed to get cluster version")
			return nil
		}

		found, namespacedName := upgradeJobNameFromLockedClusterVersion(version)
		if !found {
			return nil
		}

		return []reconcile.Request{{NamespacedName: namespacedName}}
	}
}

// upgradeJobNameFromLockedClusterVersion returns the upgrade job name from the locked cluster version.
// If the cluster version is not locked, it returns false.
func upgradeJobNameFromLockedClusterVersion(cv configv1.ClusterVersion) (ok bool, nn types.NamespacedName) {
	job := cv.GetAnnotations()[JobLockAnnotation]
	if job == "" {
		return false, types.NamespacedName{}
	}

	jobParts := strings.Split(job, "/")
	if len(jobParts) != 2 {
		return false, types.NamespacedName{}
	}

	return true, types.NamespacedName{
		Namespace: jobParts[0],
		Name:      jobParts[1],
	}
}

// setStatusCondition is a wrapper for apimeta.SetStatusCondition that sets the LastTransitionTime to r.Clock.Now().
func (r *UpgradeJobReconciler) setStatusCondition(conditions *[]metav1.Condition, newCondition metav1.Condition) (changed bool) {
	newCondition.LastTransitionTime = metav1.NewTime(r.Clock.Now())
	return apimeta.SetStatusCondition(conditions, newCondition)
}

// runHealthCheck runs the health check for the given health check type and returns true if the health check is done.
func (r *UpgradeJobReconciler) runHealthCheck(
	ctx context.Context,
	uj *managedupgradev1beta1.UpgradeJob,
	version configv1.ClusterVersion,
	healthConfig managedupgradev1beta1.UpgradeJobHealthCheck,
	healthConditionType string,
	jobHealthFailedReason string,
) (bool, error) {

	healthCond := apimeta.FindStatusCondition(uj.Status.Conditions, healthConditionType)
	if healthCond == nil {
		// Record the start of the health checks for time-out purposes
		r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
			Type:    healthConditionType,
			Status:  metav1.ConditionFalse,
			Message: "Health checks started",
			Reason:  managedupgradev1beta1.UpgradeJobReasonInProgress,
		})
		return false, r.Status().Update(ctx, uj)
	}
	if healthCond.Status == metav1.ConditionTrue {
		return true, nil
	}
	healthy := healthConfig.SkipDegradedOperatorsCheck || !healthcheck.IsOperatorDegraded(version)
	if !healthy {
		if r.Clock.Now().After(healthCond.LastTransitionTime.Add(healthConfig.Timeout.Duration)) {
			r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
				Type:    managedupgradev1beta1.UpgradeJobConditionFailed,
				Status:  metav1.ConditionTrue,
				Reason:  jobHealthFailedReason,
				Message: fmt.Sprintf("Health checks timed out after %s", healthConfig.Timeout.Duration.String()),
			})
			return false, r.Status().Update(ctx, uj)
		}
		return false, nil
	}
	r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
		Type:    healthConditionType,
		Status:  metav1.ConditionTrue,
		Message: "Health checks ok",
		Reason:  managedupgradev1beta1.UpgradeJobReasonCompleted,
	})
	return true, r.Status().Update(ctx, uj)
}

func (r *UpgradeJobReconciler) cleanupLock(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) error {
	var version configv1.ClusterVersion
	if err := r.Get(ctx, types.NamespacedName{
		Name: r.ManagedUpstreamClusterVersionName,
	}, &version); err != nil {
		return fmt.Errorf("failed to get cluster version: %w", err)
	}

	lockingJob, hasLockingJob := version.Annotations[JobLockAnnotation]
	if hasLockingJob && lockingJob == uj.Namespace+"/"+uj.Name {
		delete(version.Annotations, JobLockAnnotation)
		if err := r.Update(ctx, &version); err != nil {
			return fmt.Errorf("failed to unlock cluster version: %w", err)
		}
	}

	return nil
}

// tryLockClusterVersion tries to lock the cluster version for the given upgrade job
func (r *UpgradeJobReconciler) tryLockClusterVersion(ctx context.Context, version *configv1.ClusterVersion, lockVal string) error {
	if version.Annotations == nil {
		version.Annotations = map[string]string{}
	}

	lockingJob, hasLockingJob := version.Annotations[JobLockAnnotation]
	if hasLockingJob && lockingJob != lockVal {
		return fmt.Errorf("cluster version is locked by %s", lockingJob)
	} else if !hasLockingJob {
		version.Annotations[JobLockAnnotation] = lockVal
		// There is no race condition between the Get and Update calls because the server will reject the update with a Conflict error if the resource has been modified since the Get call.
		if err := r.Client.Update(ctx, version); err != nil {
			return fmt.Errorf("failed to lock cluster version: %w", err)
		}
	}

	return nil
}

// executeHooks executes hooks for the given event and tracking key.
// It returns true if the job matching the given event and tracking key is finished.
// Tracking key may be empty if the event is unique in the lifetime of the job.
// It does not return an error if the hook fails, only if an error happens during job creation or job tracking.
// executeHooks directly updates the status of the upgrade job if a hook influencing the outcome fails.
func (r *UpgradeJobReconciler) executeHooks(ctx context.Context, uj *managedupgradev1beta1.UpgradeJob, event managedupgradev1beta1.UpgradeEvent, trackingKey string, addEventInfo map[string]any, cutoffTime time.Time) (bool, error) {
	l := log.FromContext(ctx).WithValues("event", event, "trackingKey", trackingKey)

	var allHooks managedupgradev1beta1.UpgradeJobHookList
	if err := r.List(ctx, &allHooks, client.InNamespace(uj.Namespace)); err != nil {
		return false, fmt.Errorf("failed to list hooks: %w", err)
	}

	hooks := make([]managedupgradev1beta1.UpgradeJobHook, 0, len(allHooks.Items))
	for _, hook := range allHooks.Items {
		if !slices.Contains(hook.Spec.Events, event) {
			continue
		}
		if !cutoffTime.IsZero() && hook.CreationTimestamp.After(cutoffTime) {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(&hook.Spec.Selector)
		if err != nil {
			l.Error(err, "failed to parse hook selector")
			continue
		}
		if !sel.Matches(labels.Set(uj.Labels)) {
			continue
		}
		if ok, upd := hook.Claim(uj); ok {
			if upd {
				l.Info("claimed hook", "hook", hook.Name)
				if err := r.Status().Update(ctx, &hook); err != nil {
					return false, err
				}
			}
			hooks = append(hooks, hook)
		}
	}

	var hasMatchingDisruptiveHook bool
	for _, hook := range hooks {
		hasMatchingDisruptiveHook = hasMatchingDisruptiveHook || hook.Spec.Disruptive
	}

	activeJobs := []string{}
	errors := []error{}
	failedJobs := []string{}
	jobsRequestingUpgradeSkip := []string{}
	for _, hook := range hooks {
		jobs, err := r.jobForUpgradeJobAndHook(ctx, uj, hook, event, trackingKey, addEventInfo, hookJobMeta{MatchesDisruptiveHooks: hasMatchingDisruptiveHook})
		if err != nil {
			errors = append(errors, err)
			continue
		}
		for _, job := range jobs {

			if job.Status == managedupgradev1beta1.HookJobTrackerStatusActive {
				activeJobs = append(activeJobs, job.UpgradeJobHookName)
				continue
			}

			if job.Status == managedupgradev1beta1.HookJobTrackerStatusFailed {
				// NOTE(aa) There's a KEP to change the PodFailurePolicy reason to include the name of the specific policy that caused the failure (`PodFailurePolicy_<name>`).
				// Prefix checking will still work even if that gets implemented.
				if hook.Spec.PodFailurePolicySkipsUpgrade && strings.HasPrefix(job.Reason, managedupgradev1beta1.HookJobTrackerReasonPodFailurePolicy) {
					jobsRequestingUpgradeSkip = append(jobsRequestingUpgradeSkip, fmt.Sprintf("hook %q caused upgrade skip: %s", hook.Name, job.Message))
				} else if hook.Spec.GetFailurePolicy() == managedupgradev1beta1.FailurePolicyIgnore {
					l.Info("hook failed but failure policy is ignore", "hook", hook.Name, "message", job.Message)
				} else {
					failedJobs = append(failedJobs, fmt.Sprintf("hook %q failed: %s", hook.Name, job.Message))
				}
			}
		}
	}
	if err := multierr.Combine(errors...); err != nil {
		return false, err
	}

	if len(activeJobs) > 0 {
		l.Info("waiting for hooks to complete", "activeJobs", activeJobs)
		return false, nil
	}

	jobFinished := apimeta.FindStatusCondition(uj.Status.Conditions, managedupgradev1beta1.UpgradeJobConditionSucceeded) != nil ||
		apimeta.FindStatusCondition(uj.Status.Conditions, managedupgradev1beta1.UpgradeJobConditionFailed) != nil
	if len(failedJobs) > 0 && event.InfluencesOutcome() && !jobFinished {
		r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
			Type:    managedupgradev1beta1.UpgradeJobConditionFailed,
			Status:  metav1.ConditionTrue,
			Reason:  managedupgradev1beta1.UpgradeJobReasonHookFailed,
			Message: strings.Join(failedJobs, ", "),
		})
		return false, r.Status().Update(ctx, uj)
	} else if len(jobsRequestingUpgradeSkip) > 0 && event.CanSkipUpdate() && !jobFinished {
		r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
			Type:    managedupgradev1beta1.UpgradeJobConditionSucceeded,
			Status:  metav1.ConditionTrue,
			Reason:  managedupgradev1beta1.UpgradeJobReasonHookRequestedSkip,
			Message: strings.Join(jobsRequestingUpgradeSkip, ", "),
		})
		return false, r.Status().Update(ctx, uj)
	} else {
		if len(failedJobs) > 0 {
			l.Info("hooks failed but event does not influence outcome", "failedJobs", failedJobs, "jobAlreadyFinished", jobFinished)
		}
		if len(jobsRequestingUpgradeSkip) > 0 {
			l.Info("hooks requested upgrade skip but skip is not possible at this point", "jobsRequestingUpgradeSkip", jobsRequestingUpgradeSkip, "jobAlreadyFinished", jobFinished)
		}
	}

	return true, nil
}

type hookJobMeta struct {
	MatchesDisruptiveHooks bool `json:"matchesDisruptiveHooks"`
}

func (r *UpgradeJobReconciler) jobForUpgradeJobAndHook(
	ctx context.Context,
	uj *managedupgradev1beta1.UpgradeJob,
	hook managedupgradev1beta1.UpgradeJobHook,
	event managedupgradev1beta1.UpgradeEvent,
	trackingKey string,
	addEventInfo map[string]any,
	meta hookJobMeta,
) ([]managedupgradev1beta1.HookJobTracker, error) {
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs, client.InNamespace(uj.Namespace), client.MatchingLabels(jobLabels(uj.Name, hook.Name, event, trackingKey))); err != nil {
		return nil, err
	}

	jobStatus := findTrackedHookJob(hook.Name, string(event), trackingKey, *uj)
	slices.Grow(jobStatus, len(jobs.Items))
	for _, job := range jobs.Items {
		st, msg, rsn := hookStatusFromJob(job)
		jobStatus = append(jobStatus, managedupgradev1beta1.HookJobTracker{
			HookEvent:          string(event),
			TrackingKey:        trackingKey,
			UpgradeJobHookName: hook.Name,
			Status:             st,
			Message:            msg,
			Reason:             rsn,
		})
	}

	if len(jobStatus) > 0 {
		return jobStatus, nil
	}

	_, err := r.createHookJob(ctx, hook, uj, event, trackingKey, addEventInfo, meta)
	return []managedupgradev1beta1.HookJobTracker{{
		HookEvent:          string(event),
		TrackingKey:        trackingKey,
		UpgradeJobHookName: hook.Name,
		Status:             managedupgradev1beta1.HookJobTrackerStatusActive,
	}}, err
}

func (r *UpgradeJobReconciler) createHookJob(
	ctx context.Context,
	hook managedupgradev1beta1.UpgradeJobHook,
	uj *managedupgradev1beta1.UpgradeJob,
	event managedupgradev1beta1.UpgradeEvent,
	trackingKey string,
	addEventInfo map[string]any,
	meta hookJobMeta,
) (batchv1.Job, error) {
	l := log.FromContext(ctx)
	tmpl := hook.Spec.Template.DeepCopy()

	ll := make(map[string]string)
	maps.Copy(ll, tmpl.Labels)
	maps.Copy(ll, jobLabels(uj.Name, hook.Name, event, trackingKey))

	normalizedEvent := map[string]any{}
	maps.Copy(normalizedEvent, addEventInfo)
	normalizedEvent["name"] = string(event)

	normalizedUJ, err := normalizeAsJson(uj)
	if err != nil {
		return batchv1.Job{}, fmt.Errorf("failed to normalize upgrade job: %w", err)
	}

	normalizedMeta, err := normalizeAsJson(meta)
	if err != nil {
		return batchv1.Job{}, fmt.Errorf("failed to normalize hook job meta: %w", err)
	}

	evm := map[string]any{
		"EVENT": normalizedEvent,
		"JOB":   normalizedUJ,
		"META":  normalizedMeta,
	}

	flattenInto("EVENT", normalizedEvent, evm)
	flattenInto("JOB", normalizedUJ, evm)
	flattenInto("META", normalizedMeta, evm)

	envs := make([]corev1.EnvVar, 0, len(evm))
	for k, v := range evm {
		mv, err := json.Marshal(v)
		if err != nil {
			l.Info("failed to marshal value", "key", k, "value", v, "error", err)
			continue
		}
		envs = append(envs, corev1.EnvVar{Name: k, Value: string(mv)})
	}
	slices.SortFunc(envs, func(a, b corev1.EnvVar) int {
		return strings.Compare(a.Name, b.Name)
	})

	for i := range tmpl.Spec.Template.Spec.InitContainers {
		tmpl.Spec.Template.Spec.InitContainers[i].Env = append(tmpl.Spec.Template.Spec.InitContainers[i].Env, envs...)
	}
	for i := range tmpl.Spec.Template.Spec.Containers {
		tmpl.Spec.Template.Spec.Containers[i].Env = append(tmpl.Spec.Template.Spec.Containers[i].Env, envs...)
	}

	job := batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        jobName(uj.Name, hook.Name, string(event), "hook"),
			Namespace:   uj.Namespace,
			Annotations: tmpl.Annotations,
			Labels:      ll,
			Finalizers:  []string{UpgradeJobHookJobTrackerFinalizer},
		},
		Spec: tmpl.Spec,
	}

	if err := ctrl.SetControllerReference(uj, &job, r.Scheme); err != nil {
		return batchv1.Job{}, fmt.Errorf("failed to set controller reference: %w", err)
	}

	if err := r.Create(ctx, &job); err != nil {
		return batchv1.Job{}, fmt.Errorf("failed to create hook job: %w", err)
	}

	return job, nil
}

func jobName(elems ...string) string {
	name := strings.Join(elems, "-")
	name = strings.ToLower(name)
	if len(name) > 63 {
		digest := sha256.Sum256([]byte(name))
		return name[0:52] + "-" + hex.EncodeToString(digest[0:])[0:10]
	}
	return name
}

func jobLabels(jobName, hookName string, event managedupgradev1beta1.UpgradeEvent, trackingKey string) map[string]string {
	return map[string]string{
		hookJobTrackingLabelUpgradeJobHook: hookName,
		hookJobTrackingLabelUpgradeJob:     jobName,
		hookJobTrackingLabelEvent:          string(event),
		hookJobTrackingLabelTrackingKey:    trackingKey,
	}
}

// isJobFinished checks whether the given Job has finished execution.
// It does not discriminate between successful and failed terminations.
func isJobFinished(j batchv1.Job) bool {
	for _, c := range j.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// jobFailedCondition returns the JobCondition with type JobFailed if it exists and is true, nil otherwise.
func jobFailedCondition(j batchv1.Job) *batchv1.JobCondition {
	for _, c := range j.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return &c
		}
	}
	return nil
}

func normalizeAsJson(obj any) (normalized map[string]any, err error) {
	b, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}

	err = json.Unmarshal(b, &normalized)
	return
}

// flattenInto takes normalized JSON and flattens objects into target.
// For example, {"a": {"b": 1}} becomes {"a_b": 1}.
func flattenInto(prefix string, obj any, target map[string]any) {
	fmtPrefix := func(s string) string {
		if s != "" {
			s += "_"
		}
		return s
	}

	switch o := obj.(type) {
	case map[string]any:
		for k, v := range o {
			flattenInto(fmtPrefix(prefix)+cleanEnvVarName(k), v, target)
		}
	case []any:
		for i, v := range o {
			flattenInto(fmtPrefix(prefix)+strconv.Itoa(i), v, target)
		}
	default:
		target[prefix] = o
	}
}

var envVarAllowedChars = regexp.MustCompile("[^a-zA-Z0-9_]")

func cleanEnvVarName(name string) string {
	return envVarAllowedChars.ReplaceAllString(name, "_")
}

func (r *UpgradeJobReconciler) trackHookJobs(ctx context.Context, req ctrl.Request) error {
	l := log.FromContext(ctx).WithName("UpgradeJobReconciler.trackHookJobs")
	var uj managedupgradev1beta1.UpgradeJob
	err := r.Get(ctx, req.NamespacedName, &uj)

	if err != nil && apierrors.IsNotFound(err) {
		//
		l.Info("upgrade job not found, cleaning tracking finalizers")
		return r.cleanupHookJobTrackingFinalizers(ctx, req.NamespacedName)
	} else if err != nil {
		return err
	}

	var jl batchv1.JobList
	if err := r.List(ctx, &jl, client.MatchingLabels{hookJobTrackingLabelUpgradeJob: uj.Name}, client.InNamespace(uj.Namespace)); err != nil {
		return err
	}

	tr := make([]managedupgradev1beta1.HookJobTracker, 0, len(jl.Items))
	for _, j := range jl.Items {
		s := managedupgradev1beta1.HookJobTracker{
			HookEvent:          j.Labels[hookJobTrackingLabelEvent],
			TrackingKey:        j.Labels[hookJobTrackingLabelTrackingKey],
			UpgradeJobHookName: j.Labels[hookJobTrackingLabelUpgradeJobHook],
		}

		s.Status, s.Message, s.Reason = hookStatusFromJob(j)

		tr = append(tr, s)
	}

	currentAndCompleted := sets.New(tr...)
	// Add already completed jobs that might have been deleted back.
	for _, s := range uj.Status.HookJobTracker {
		if s.Status != managedupgradev1beta1.HookJobTrackerStatusActive {
			currentAndCompleted.Insert(s)
		}
	}

	if !sets.New(uj.Status.HookJobTracker...).Equal(currentAndCompleted) {
		uj.Status.HookJobTracker = currentAndCompleted.UnsortedList()
		slices.SortFunc(uj.Status.HookJobTracker, func(a, b managedupgradev1beta1.HookJobTracker) int {
			return strings.Compare(a.UpgradeJobHookName+a.HookEvent+a.TrackingKey, b.UpgradeJobHookName+b.HookEvent+b.TrackingKey)
		})
		if err := r.Status().Update(ctx, &uj); err != nil {
			return err
		}
	}

	// After updating the status we can remove the finalizers from finished jobs.
	// note: We should not reload the jobs here, as we might miss jobs that were just completed while
	// we were updating the status.
	errs := make([]error, 0, len(jl.Items))
	for _, j := range jl.Items {
		if !isJobFinished(j) {
			continue
		}
		if controllerutil.RemoveFinalizer(&j, UpgradeJobHookJobTrackerFinalizer) {
			errs = append(errs, r.Update(ctx, &j))
		}
	}

	return multierr.Combine(errs...)
}

func hookStatusFromJob(j batchv1.Job) (status managedupgradev1beta1.HookJobTrackerStatus, msg string, rsn string) {
	status = managedupgradev1beta1.HookJobTrackerStatusActive
	if isJobFinished(j) {
		status = managedupgradev1beta1.HookJobTrackerStatusComplete
		if c := jobFailedCondition(j); c != nil {
			status = managedupgradev1beta1.HookJobTrackerStatusFailed
			msg = c.Message
			rsn = c.Reason
		}
	}
	return
}

func (r *UpgradeJobReconciler) cleanupHookJobTrackingFinalizers(ctx context.Context, nn types.NamespacedName) error {
	var jl batchv1.JobList
	if err := r.List(ctx, &jl, client.MatchingLabels{hookJobTrackingLabelUpgradeJob: nn.Name}, client.InNamespace(nn.Namespace)); err != nil {
		return err
	}

	errs := make([]error, 0, len(jl.Items))
	for _, j := range jl.Items {
		if controllerutil.RemoveFinalizer(&j, UpgradeJobHookJobTrackerFinalizer) {
			errs = append(errs, r.Update(ctx, &j))
		}
	}

	return multierr.Combine(errs...)
}

func findTrackedHookJob(ujhookName, event, trackingKey string, uj managedupgradev1beta1.UpgradeJob) []managedupgradev1beta1.HookJobTracker {
	f := make([]managedupgradev1beta1.HookJobTracker, 0, len(uj.Status.HookJobTracker))
	for _, h := range uj.Status.HookJobTracker {
		if h.UpgradeJobHookName == ujhookName && h.HookEvent == event && h.TrackingKey == trackingKey {
			f = append(f, h)
		}
	}
	return f
}

// pauseUnpauseMachineConfigPools pauses or unpauses the machine config pools that match the given selectors in .Spec.MachineConfigPools and have a delay set.
// The decision to pause or unpause is based on `pool.DelayUpgrade.DelayMin` relative to the startAfter time of the upgrade job.
// It sets a timeout condition and returns an error if the delay is expired.
// It also returns an error if the machine config pools cannot be listed or updated.
// It returns false if conciliation should be stopped to wait for the next event, and true if it should continue.
func (r *UpgradeJobReconciler) pauseUnpauseMachineConfigPools(ctx context.Context, uj *managedupgradev1beta1.UpgradeJob) (bool, error) {
	l := log.FromContext(ctx).WithName("UpgradeJobReconciler.pauseUnpauseMachineConfigPools")

	var controllerManagesPools bool
	var controllerPausedPools bool
	for _, pool := range uj.Spec.MachineConfigPools {
		if pool.DelayUpgrade == (managedupgradev1beta1.UpgradeJobMachineConfigPoolDelayUpgradeSpec{}) {
			continue
		}
		timeSinceStart := r.timeSinceStartAfter(uj)
		beforeMinDelay := timeSinceStart < pool.DelayUpgrade.DelayMin.Duration
		shouldPause := beforeMinDelay
		l = l.WithValues("poolconfig_matchLabels", pool.MatchLabels, "shouldPause", shouldPause, "beforeMinDelay", beforeMinDelay, "timeSinceStart", timeSinceStart)

		sel, err := metav1.LabelSelectorAsSelector(pool.MatchLabels)
		if err != nil {
			return true, fmt.Errorf("failed to parse machine config pool selector: %w", err)
		}
		var mcpl machineconfigurationv1.MachineConfigPoolList
		if err := r.List(ctx, &mcpl, &client.ListOptions{
			LabelSelector: sel,
		}); err != nil {
			return true, fmt.Errorf("failed to list machine config pools %q: %w", pool.MatchLabels, err)
		}
		for _, mcp := range mcpl.Items {
			l = l.WithValues("pool", mcp.Name, "paused", mcp.Spec.Paused)
			controllerManagesPools = true
			controllerPausedPools = controllerPausedPools || shouldPause
			// optional delay expiry
			if mcp.Spec.Paused && !shouldPause && pool.DelayUpgrade.DelayMax.Duration > 0 && timeSinceStart >= pool.DelayUpgrade.DelayMax.Duration {
				r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
					Type:    managedupgradev1beta1.UpgradeJobConditionFailed,
					Status:  metav1.ConditionTrue,
					Reason:  managedupgradev1beta1.UpgradeJobReasonUnpausingPoolsExpired,
					Message: fmt.Sprintf("unpausing of pool %q expired", mcp.Name),
				})
				// always return an error so the current reconcile is stopped and requeued
				err := fmt.Errorf("unpausing of pool %q expired", mcp.Name)
				l.Error(err, "unpausing of pool expired", "maxDelay", pool.DelayUpgrade.DelayMax.Duration)
				return true, multierr.Combine(err, r.Status().Update(ctx, uj))
			}
			if mcp.Spec.Paused != shouldPause {
				if mcp.Spec.Paused {
					cont, err := r.executeHooks(ctx, uj, managedupgradev1beta1.EventMachineConfigPoolUnpause, mcp.Name, eventInfoUnpause(managedupgradev1beta1.UpgradeJobReasonDelayReached, mcp.Name), time.Time{})
					if err != nil {
						return true, fmt.Errorf("failed to execute unpause hooks for machine config pool %q: %w", mcp.Name, err)
					}
					if !cont {
						return false, nil
					}
				}
				l.Info("Updating machine config pools pause field", "from", mcp.Spec.Paused, "to", shouldPause)
				if mcp.Annotations == nil {
					mcp.Annotations = map[string]string{}
				}
				// Mark the MCP as managed by the upgrade job for later cleanup
				mcp.Annotations[JobLockAnnotation] = uj.Namespace + "/" + uj.Name
				mcp.Spec.Paused = shouldPause
				if err := r.Update(ctx, &mcp); err != nil {
					return true, fmt.Errorf("failed to pause/unpause machine config pool %q: %w", mcp.Name, err)
				}
			}
		}
	}

	reason := managedupgradev1beta1.UpgradeJobReasonNoManagedPools
	if controllerManagesPools {
		reason = managedupgradev1beta1.UpgradeJobReasonDelaySet
	}
	if r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
		Type:   managedupgradev1beta1.UpgradeJobConditionMachineConfigPoolsPaused,
		Status: boolToStatus(controllerPausedPools),
		Reason: reason,
	}) {
		return true, r.Status().Update(ctx, uj)
	}

	return true, nil
}

// filterPaused returns the paused and active pools from the given list of pools.
func filterPaused(ps []healthcheck.UpdatingPool) (paused []healthcheck.UpdatingPool, active []healthcheck.UpdatingPool) {
	paused = make([]healthcheck.UpdatingPool, 0, len(ps))
	active = make([]healthcheck.UpdatingPool, 0, len(ps))

	for _, p := range ps {
		if p.Paused {
			paused = append(paused, p)
		} else {
			active = append(active, p)
		}
	}
	return
}

// timeSinceStartAfter returns the time since the startAfter time of the upgrade job.
func (r *UpgradeJobReconciler) timeSinceStartAfter(uj *managedupgradev1beta1.UpgradeJob) time.Duration {
	return r.Clock.Now().Sub(uj.Spec.StartAfter.Time)
}

// nextTimedReconcile returns a requeue result for the next possible time we need to reconcile the upgrade job.
func (r *UpgradeJobReconciler) nextTimedReconcile(uj *managedupgradev1beta1.UpgradeJob) ctrl.Result {
	now := r.Clock.Now()
	var possibleTimes []time.Time
	for _, v := range uj.Spec.MachineConfigPools {
		possibleTimes = append(possibleTimes,
			uj.Spec.StartAfter.Add(v.DelayUpgrade.DelayMin.Duration),
			uj.Spec.StartAfter.Add(v.DelayUpgrade.DelayMax.Duration),
		)
	}
	possibleTimes = append(possibleTimes, uj.Spec.StartAfter.Add(uj.Spec.UpgradeTimeout.Duration))

	slices.SortFunc(possibleTimes, func(a, b time.Time) int {
		return int(a.Sub(b))
	})

	for _, t := range possibleTimes {
		if now.After(t) {
			continue
		}
		return ctrl.Result{Requeue: true, RequeueAfter: t.Sub(now)}
	}

	return ctrl.Result{}
}

// boolToStatus converts a bool to a metav1.ConditionStatus.
func boolToStatus(b bool) metav1.ConditionStatus {
	if b {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

// matchingUpgradeSuspensionWindow returns the UpgradeSuspensionWindow that matches the UpgradeJob and time or nil if none matches.
func (r *UpgradeJobReconciler) matchingUpgradeSuspensionWindow(ctx context.Context, uj managedupgradev1beta1.UpgradeJob, t time.Time) (*managedupgradev1beta1.UpgradeSuspensionWindow, error) {
	l := log.FromContext(ctx)

	var allWindows managedupgradev1beta1.UpgradeSuspensionWindowList
	if err := r.List(ctx, &allWindows, client.InNamespace(uj.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list hooks: %w", err)
	}
	for _, window := range allWindows.Items {
		sel, err := metav1.LabelSelectorAsSelector(window.Spec.JobSelector)
		if err != nil {
			l.Error(err, "failed to parse selector from window", "window", window.Name, "selector", "jobSelector")
			continue
		}
		if !sel.Matches(labels.Set(uj.Labels)) {
			continue
		}
		if t.Before(window.Spec.Start.Time) || t.After(window.Spec.End.Time) {
			continue
		}
		return &window, nil
	}

	return nil, nil
}

// checkAndMarkSkipped checks if the upgrade job should be skipped due to an UpgradeSuspensionWindow and marks it as skipped if necessary.
func (r *UpgradeJobReconciler) checkAndMarkSkipped(ctx context.Context, uj managedupgradev1beta1.UpgradeJob, now time.Time) (skipped bool, err error) {
	window, err := r.matchingUpgradeSuspensionWindow(ctx, uj, now)
	if err != nil {
		return true, fmt.Errorf("failed to search for matching upgrade suspension window: %w", err)
	}
	if window != nil {
		log.FromContext(ctx).Info("Upgrade job skipped by UpgradeSuspensionWindow", "window", window.Name, "reason", window.Spec.Reason, "start", window.Spec.Start.Time, "end", window.Spec.End.Time)
		r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
			Type:    managedupgradev1beta1.UpgradeJobConditionSucceeded,
			Status:  metav1.ConditionTrue,
			Reason:  managedupgradev1beta1.UpgradeJobReasonSkipped,
			Message: fmt.Sprintf("Upgrade job skipped by UpgradeSuspensionWindow %q, reason: %q", window.Name, window.Spec.Reason),
		})
		return true, r.Status().Update(ctx, &uj)
	}
	return false, nil
}

// cleanupMachineConfigPools removes the JobLockAnnotation from all machine config pools that have it set to the upgrade job and unpauses annotated pools if they are paused.
func (r *UpgradeJobReconciler) cleanupMachineConfigPools(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) error {
	l := log.FromContext(ctx).WithName("UpgradeJobReconciler.cleanupMachineConfigPools")

	var mcpl machineconfigurationv1.MachineConfigPoolList
	if err := r.List(ctx, &mcpl); err != nil {
		return fmt.Errorf("failed to list machine config pools: %w", err)
	}

	errs := make([]error, 0, len(mcpl.Items))
	for _, mcp := range mcpl.Items {
		if mcp.Annotations[JobLockAnnotation] != uj.Namespace+"/"+uj.Name {
			continue
		}
		delete(mcp.Annotations, JobLockAnnotation)
		if mcp.Spec.Paused {
			l.Info("unpausing machine config pool", "pool", mcp.Name)
			mcp.Spec.Paused = false
			if _, err := r.executeHooks(ctx, &uj, managedupgradev1beta1.EventMachineConfigPoolUnpause, mcp.Name, eventInfoUnpause(managedupgradev1beta1.UpgradeJobReasonCompleted, mcp.Name), time.Time{}); err != nil {
				errs = append(errs, fmt.Errorf("failed to execute unpause hooks for machine config pool %q: %w", mcp.Name, err))
				continue
			}
		}
		if err := r.Update(ctx, &mcp); err != nil {
			errs = append(errs, fmt.Errorf("failed to cleanup machine config pool %q: %w", mcp.Name, err))
		}
	}

	return multierr.Combine(errs...)
}

func (r *UpgradeJobReconciler) pauseMachinePoolsOnFailure(ctx context.Context, uj managedupgradev1beta1.UpgradeJob) error {
	l := log.FromContext(ctx).WithName("UpgradeJobReconciler.pauseMachinePoolsOnFailure")

	if !uj.Spec.PauseMachineConfigPoolsOnFailure.Enabled {
		return nil
	}
	if cond := apimeta.FindStatusCondition(uj.Status.Conditions, managedupgradev1beta1.UpgradeJobConditionMachineConfigPoolsPaused); cond != nil &&
		cond.Reason == managedupgradev1beta1.UpgradeJobReasonPausedOnFailure && cond.Status == metav1.ConditionTrue {
		l.Info("machine config pools already paused on failure")
		return nil
	}

	selector, err := metav1.LabelSelectorAsSelector(&uj.Spec.PauseMachineConfigPoolsOnFailure.Selector)
	if err != nil {
		return fmt.Errorf("failed to parse machine config pool selector: %w", err)
	}
	var mcpl machineconfigurationv1.MachineConfigPoolList
	if err := r.List(ctx, &mcpl, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return fmt.Errorf("failed to list machine config pools: %w", err)
	}
	var errs []error
	for _, mcp := range mcpl.Items {
		if mcp.Spec.Paused {
			continue
		}
		if mcp.Status.MachineCount == mcp.Status.UpdatedMachineCount {
			continue
		}
		l.Info("pausing machine config pool due to upgrade job failure", "pool", mcp.Name)
		mcp.Spec.Paused = true
		if err := r.Update(ctx, &mcp); err != nil {
			errs = append(errs, fmt.Errorf("failed to pause machine config pool %q: %w", mcp.Name, err))
		}
	}
	if changed := r.setStatusCondition(&uj.Status.Conditions, metav1.Condition{
		Type:   managedupgradev1beta1.UpgradeJobConditionMachineConfigPoolsPaused,
		Status: metav1.ConditionTrue,
		Reason: managedupgradev1beta1.UpgradeJobReasonPausedOnFailure,
	}); changed {
		if err := r.Status().Update(ctx, &uj); err != nil {
			errs = append(errs, fmt.Errorf("failed to update upgrade job status: %w", err))
		}
	}

	return multierr.Combine(errs...)
}

func eventInfoWithReason(reason string) map[string]any {
	return map[string]any{
		"reason": reason,
	}
}

func eventInfoUnpause(reason, mcpName string) map[string]any {
	return map[string]any{
		"pool":   mcpName,
		"reason": reason,
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
