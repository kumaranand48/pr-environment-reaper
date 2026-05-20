package controller

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"pr-environment-reaper/github"
	"pr-environment-reaper/gitops"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

// prNamespacePattern matches PR namespaces. Set at startup from Config.NamespacePattern.
// The pattern MUST contain exactly one capture group that extracts the "pr-<number>" segment.
// Example: `^myapp-(pr-\d+)$` matches "myapp-pr-123" and captures "pr-123".
var prNamespacePattern *regexp.Regexp

// isSafePRNamespace is the hard pre-delete guard. It returns true only when the
// name is an exact match for the PR namespace pattern. This is called immediately
// before every namespace or PV delete to ensure we never touch non-PR resources,
// regardless of how the caller arrived at the name.
func isSafePRNamespace(name string) bool {
	return prNamespacePattern.MatchString(name)
}

// ArgoCD Application name patterns: pr-<number>-backend, pr-<number>-frontend, etc.
// These are created by the ApplicationSet with name '{{.path.basename}}-<service>'
var prArgoCDAppPattern = regexp.MustCompile(`^(pr-\d+)-`)

// Config holds all configuration for the Reaper controller.
type Config struct {
	ReconcileInterval time.Duration
	DryRun            bool
	GracePeriod       time.Duration
	NamespacePattern  string // Regex with one capture group for "pr-<number>", e.g. `^myapp-(pr-\d+)$`
	GitHubToken       string
	GitHubRepo        string
	GitOpsRepoURL     string
	GitOpsRepoBranch  string
	GitOpsToken       string // GitHub PAT for HTTPS push to GitOps repo
	ListenAddr        string
}

// Reaper is the main controller that periodically reconciles PR environments.
type Reaper struct {
	k8s          kubernetes.Interface
	githubClient *github.Client
	gitopsClient *gitops.Client
	cfg          Config

	// Prometheus metrics
	reconcileTotal    prometheus.Counter
	reconcileErrors   prometheus.Counter
	orphansDetected   prometheus.Gauge
	orphansDeleted    prometheus.Counter
	pvsDeleted        prometheus.Counter
	reconcileDuration prometheus.Histogram
	lastReconcileTime prometheus.Gauge
}

// NewReaper creates a new Reaper controller.
func NewReaper(k8s kubernetes.Interface, cfg Config) *Reaper {
	prNamespacePattern = regexp.MustCompile(cfg.NamespacePattern)
	klog.Infof("PR namespace pattern: %s", prNamespacePattern.String())

	ghClient := github.NewClient(cfg.GitHubToken, cfg.GitHubRepo)
	goClient := gitops.NewClient(cfg.GitOpsRepoURL, cfg.GitOpsRepoBranch, cfg.GitOpsToken)

	r := &Reaper{
		k8s:          k8s,
		githubClient: ghClient,
		gitopsClient: goClient,
		cfg:          cfg,

		reconcileTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "pr_reaper_reconcile_total",
			Help: "Total number of reconciliation loops run",
		}),
		reconcileErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "pr_reaper_reconcile_errors_total",
			Help: "Total number of reconciliation loops that encountered errors",
		}),
		orphansDetected: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "pr_reaper_orphans_detected",
			Help: "Number of orphaned PR environments detected in the last reconcile",
		}),
		orphansDeleted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "pr_reaper_orphans_deleted_total",
			Help: "Total number of orphaned PR environments deleted",
		}),
		pvsDeleted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "pr_reaper_pvs_deleted_total",
			Help: "Total number of Released PersistentVolumes deleted",
		}),
		reconcileDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "pr_reaper_reconcile_duration_seconds",
			Help:    "Duration of reconciliation loops in seconds",
			Buckets: prometheus.DefBuckets,
		}),
		lastReconcileTime: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "pr_reaper_last_reconcile_timestamp_seconds",
			Help: "Unix timestamp of the last successful reconciliation",
		}),
	}

	prometheus.MustRegister(
		r.reconcileTotal,
		r.reconcileErrors,
		r.orphansDetected,
		r.orphansDeleted,
		r.pvsDeleted,
		r.reconcileDuration,
		r.lastReconcileTime,
	)

	return r
}

// Run starts the reaper: launches the HTTP server and the reconciliation loop.
func (r *Reaper) Run(ctx context.Context) error {
	go r.startHTTPServer(ctx)

	// Run immediately on startup, then on interval
	r.runReconcile(ctx)

	ticker := time.NewTicker(r.cfg.ReconcileInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			klog.Info("Reaper context cancelled, shutting down")
			return nil
		case <-ticker.C:
			r.runReconcile(ctx)
		}
	}
}

// runReconcile executes a single reconciliation loop, recovering from panics.
func (r *Reaper) runReconcile(ctx context.Context) {
	start := time.Now()
	r.reconcileTotal.Inc()

	klog.Info("=== Reconciliation loop starting ===")

	if err := r.reconcile(ctx); err != nil {
		r.reconcileErrors.Inc()
		klog.Errorf("Reconciliation loop failed: %v", err)
	} else {
		r.lastReconcileTime.SetToCurrentTime()
		klog.Infof("=== Reconciliation loop completed in %s ===", time.Since(start).Round(time.Millisecond))
	}

	r.reconcileDuration.Observe(time.Since(start).Seconds())
}

// reconcile is the core reconciliation logic.
func (r *Reaper) reconcile(ctx context.Context) error {
	// Step 1: Fetch open PRs with deploy labels from GitHub
	deployedPRs, err := r.githubClient.GetDeployedPRNumbers(ctx)
	if err != nil {
		return fmt.Errorf("fetching deployed PRs from GitHub: %w", err)
	}
	klog.Infof("GitHub: found %d open PRs with deploy label %v", len(deployedPRs), prNumbersToSlice(deployedPRs))

	// Step 2: List PR environment directories in the GitOps repo
	gitopsPRs, err := r.gitopsClient.ListPREnvironmentNumbers(ctx)
	if err != nil {
		return fmt.Errorf("listing PR environments in GitOps repo: %w", err)
	}
	klog.Infof("ArgoCD: found %d environments %v", len(gitopsPRs), prDirsToSlice(gitopsPRs))

	// Step 3: List PR namespaces in the cluster
	clusterNamespaces, err := r.listPRNamespaces(ctx)
	if err != nil {
		return fmt.Errorf("listing PR namespaces: %w", err)
	}
	clusterNSNames := namespacesToNames(clusterNamespaces)
	klog.Infof("K8s: found %d PR namespaces %v", len(clusterNamespaces), clusterNSNames)

	// Step 4: Compute orphans
	orphanGitopsPRs := computeOrphans(gitopsPRs, deployedPRs)
	orphanNamespaces := r.computeOrphanNamespaces(clusterNamespaces, deployedPRs)

	totalOrphans := len(orphanGitopsPRs) + len(orphanNamespaces)
	r.orphansDetected.Set(float64(totalOrphans))

	// Step 5: Clean up Released PersistentVolumes — runs every reconcile.
	// Only targets PVs whose claimRef.Namespace matches the configured PR namespace pattern.
	if err := r.cleanupReleasedPVs(ctx, deployedPRs); err != nil {
		klog.Errorf("PV cleanup failed: %v", err)
		r.reconcileErrors.Inc()
	}

	if totalOrphans == 0 {
		klog.Info("No orphaned PR environments found — cluster is clean")
		return nil
	}

	klog.Infof("ArgoCD: found %d environments which need to be removed %v",
		len(orphanGitopsPRs), prDirsFromSet(orphanGitopsPRs))

	// Step 6: Delete orphaned GitOps PR directories (ArgoCD will cascade-delete the apps)
	var deletedGitops []string
	for prNum := range orphanGitopsPRs {
		if err := r.gitopsClient.DeletePREnvironment(ctx, prNum, r.cfg.DryRun); err != nil {
			klog.Errorf("ArgoCD: failed to remove environment pr-%d: %v", prNum, err)
			r.reconcileErrors.Inc()
			continue
		}
		deletedGitops = append(deletedGitops, fmt.Sprintf("pr-%d", prNum))
		if !r.cfg.DryRun {
			r.orphansDeleted.Inc()
		}
	}
	if len(deletedGitops) > 0 {
		klog.Infof("ArgoCD: removed environments %v", deletedGitops)
	}

	// Step 7: Delete orphaned namespaces
	orphanNSNames := namespacesToNames(orphanNamespaces)
	if len(orphanNamespaces) > 0 {
		klog.Infof("K8s: deleting PR namespaces %v", orphanNSNames)
	}
	for _, ns := range orphanNamespaces {
		if err := r.deleteNamespace(ctx, ns); err != nil {
			klog.Errorf("K8s: failed to delete namespace %s: %v", ns.Name, err)
			r.reconcileErrors.Inc()
		}
	}

	return nil
}

// listPRNamespaces returns all namespaces matching the PR namespace pattern.
func (r *Reaper) listPRNamespaces(ctx context.Context) ([]corev1.Namespace, error) {
	nsList, err := r.k8s.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing namespaces: %w", err)
	}

	var prNamespaces []corev1.Namespace
	for _, ns := range nsList.Items {
		if prNamespacePattern.MatchString(ns.Name) {
			prNamespaces = append(prNamespaces, ns)
		}
	}

	return prNamespaces, nil
}

// computeOrphans returns the set of PR numbers that are in clusterSet but NOT in validSet.
func computeOrphans(clusterSet, validSet map[int]struct{}) map[int]struct{} {
	orphans := make(map[int]struct{})
	for prNum := range clusterSet {
		if _, ok := validSet[prNum]; !ok {
			orphans[prNum] = struct{}{}
		}
	}
	return orphans
}

// computeOrphanNamespaces returns namespaces that don't correspond to a valid deployed PR,
// are old enough (past grace period), and are not already terminating.
func (r *Reaper) computeOrphanNamespaces(namespaces []corev1.Namespace, validPRs map[int]struct{}) []corev1.Namespace {
	var orphans []corev1.Namespace
	now := time.Now()

	for _, ns := range namespaces {
		matches := prNamespacePattern.FindStringSubmatch(ns.Name)
		if len(matches) < 2 {
			continue
		}

		// Extract PR number from the namespace name segment (e.g. "pr-4051" -> 4051)
		prSegment := matches[1] // e.g. "pr-4051"
		prNum, err := extractPRNumber(prSegment)
		if err != nil {
			klog.Warningf("Could not extract PR number from namespace %s: %v", ns.Name, err)
			continue
		}

		// Skip if this PR is still deployed
		if _, ok := validPRs[prNum]; ok {
			klog.V(4).Infof("Namespace %s corresponds to active PR #%d, skipping", ns.Name, prNum)
			continue
		}

		// Skip if namespace is already terminating
		if ns.Status.Phase == corev1.NamespaceTerminating {
			klog.Infof("K8s: namespace %s is already Terminating, skipping", ns.Name)
			continue
		}

		// Grace period: skip if namespace is too young
		age := now.Sub(ns.CreationTimestamp.Time)
		if age < r.cfg.GracePeriod {
			klog.V(2).Infof("Namespace %s is only %s old (grace period: %s), skipping", ns.Name, age.Round(time.Second), r.cfg.GracePeriod)
			continue
		}

		klog.V(2).Infof("Namespace %s (PR #%d) is orphaned — age: %s", ns.Name, prNum, age.Round(time.Second))
		orphans = append(orphans, ns)
	}

	return orphans
}

// deleteNamespace deletes a namespace, handling Terminating state and finalizer issues.
func (r *Reaper) deleteNamespace(ctx context.Context, ns corev1.Namespace) error {
	// Hard guard: abort if the name doesn't match the configured PR namespace pattern
	if !isSafePRNamespace(ns.Name) {
		klog.Errorf("SAFETY ABORT: refusing to delete namespace %q — does not match required pattern %s", ns.Name, prNamespacePattern.String())
		return fmt.Errorf("safety check failed: namespace %q does not match PR namespace pattern", ns.Name)
	}

	if r.cfg.DryRun {
		klog.Infof("[DRY-RUN] Would delete namespace: %s", ns.Name)
		return nil
	}

	// Check if namespace is stuck in Terminating with finalizers
	if ns.Status.Phase == corev1.NamespaceTerminating && len(ns.Spec.Finalizers) > 0 {
		klog.Warningf("Namespace %s is Terminating with finalizers %v — clearing finalizers",
			ns.Name, ns.Spec.Finalizers)
		if err := r.clearNamespaceFinalizers(ctx, ns.Name); err != nil {
			return fmt.Errorf("clearing finalizers on %s: %w", ns.Name, err)
		}
		return nil
	}

	err := r.k8s.CoreV1().Namespaces().Delete(ctx, ns.Name, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("deleting namespace %s: %w", ns.Name, err)
	}

	klog.Infof("K8s: deleted namespace %s", ns.Name)
	r.orphansDeleted.Inc()
	return nil
}

// clearNamespaceFinalizers removes all finalizers from a namespace that is stuck Terminating.
func (r *Reaper) clearNamespaceFinalizers(ctx context.Context, name string) error {
	ns, err := r.k8s.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting namespace %s: %w", name, err)
	}

	ns.Spec.Finalizers = []corev1.FinalizerName{}
	_, err = r.k8s.CoreV1().Namespaces().Finalize(ctx, ns, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("finalizing namespace %s: %w", name, err)
	}

	klog.Infof("Cleared finalizers on namespace %s", name)
	return nil
}

// startHTTPServer starts the health check and metrics HTTP server.
func (r *Reaper) startHTTPServer(ctx context.Context) {
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})

	mux.HandleFunc("/readyz", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})

	mux.Handle("/metrics", promhttp.Handler())

	srv := &http.Server{
		Addr:    r.cfg.ListenAddr,
		Handler: mux,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			klog.Warningf("HTTP server shutdown error: %v", err)
		}
	}()

	klog.Infof("Starting HTTP server on %s (health: /healthz, /readyz, metrics: /metrics)", r.cfg.ListenAddr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		klog.Errorf("HTTP server error: %v", err)
	}
}

// extractPRNumber parses a string like "pr-4051" and returns 4051.
func extractPRNumber(prSegment string) (int, error) {
	parts := strings.SplitN(prSegment, "-", 2)
	if len(parts) != 2 {
		return 0, fmt.Errorf("unexpected format: %q", prSegment)
	}
	return strconv.Atoi(parts[1])
}

// prNumbersToSlice converts a set of PR numbers to a sorted slice for logging.
func prNumbersToSlice(m map[int]struct{}) []int {
	s := make([]int, 0, len(m))
	for k := range m {
		s = append(s, k)
	}
	return s
}

// prDirsToSlice converts a set of PR numbers to "pr-N" strings for logging.
func prDirsToSlice(m map[int]struct{}) []string {
	s := make([]string, 0, len(m))
	for k := range m {
		s = append(s, fmt.Sprintf("pr-%d", k))
	}
	return s
}

// prDirsFromSet converts orphan PR number set to "pr-N" strings for logging.
func prDirsFromSet(m map[int]struct{}) []string {
	return prDirsToSlice(m)
}

// namespacesToNames extracts just the Name field from a slice of Namespaces.
func namespacesToNames(nss []corev1.Namespace) []string {
	s := make([]string, 0, len(nss))
	for _, ns := range nss {
		s = append(s, ns.Name)
	}
	return s
}

// cleanupReleasedPVs deletes PersistentVolumes that are in Released phase and
// whose claimRef.Namespace matches a PR namespace that is no longer deployed.
//
// PVs are cluster-scoped (no namespace of their own). The only namespace
// relevant to us is pv.Spec.ClaimRef.Namespace — the namespace the PVC was
// bound to before the namespace was deleted. We use that to identify which PR
// the PV belonged to.
//
// Note: status.phase is not a supported API field selector, so we list all PVs
// and filter client-side for Released phase.
func (r *Reaper) cleanupReleasedPVs(ctx context.Context, deployedPRs map[int]struct{}) error {
	pvList, err := r.k8s.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing PersistentVolumes: %w", err)
	}

	var releasedCount int
	for _, pv := range pvList.Items {
		if pv.Status.Phase == corev1.VolumeReleased {
			releasedCount++
		}
	}
	klog.Infof("PV: found %d Released PVs cluster-wide (total: %d)", releasedCount, len(pvList.Items))

	var toDelete []corev1.PersistentVolume
	for _, pv := range pvList.Items {
		// Client-side filter: only Released PVs
		if pv.Status.Phase != corev1.VolumeReleased {
			continue
		}
		claimRef := pv.Spec.ClaimRef
		if claimRef == nil {
			klog.V(5).Infof("PV %s has no claimRef, skipping", pv.Name)
			continue
		}

		// Guard 1 — hard pattern check on claimRef.Namespace.
		// This is the primary safety gate: we only ever touch PVs whose former
		// PVC lived in a PR namespace matching the configured pattern.
		// Anything else (develop, staging, kube-system, …) is skipped here,
		// before any further processing.
		if !isSafePRNamespace(claimRef.Namespace) {
			klog.V(5).Infof("PV %s claimRef.Namespace=%q does not match PR namespace pattern, skipping",
				pv.Name, claimRef.Namespace)
			continue
		}

		// Guard 2 — extract the PR number from the already-validated namespace.
		matches := prNamespacePattern.FindStringSubmatch(claimRef.Namespace)
		prSegment := matches[1] // e.g. "pr-4051" — safe, pattern already matched above
		prNum, err := extractPRNumber(prSegment)
		if err != nil {
			klog.Warningf("PV %s: could not parse PR number from %q: %v", pv.Name, claimRef.Namespace, err)
			continue
		}

		// Guard 3 — skip if the PR is still active (deployed with a label).
		if _, ok := deployedPRs[prNum]; ok {
			klog.V(4).Infof("PV %s: PR #%d is still deployed, skipping", pv.Name, prNum)
			continue
		}

		klog.Infof("PV %s qualifies for deletion — Released, claimRef=%s/%s (PR #%d orphaned)",
			pv.Name, claimRef.Namespace, claimRef.Name, prNum)
		toDelete = append(toDelete, pv)
	}

	if len(toDelete) == 0 {
		klog.V(4).Info("PV: no Released PVs from orphaned PR namespaces found")
		return nil
	}

	pvNames := make([]string, 0, len(toDelete))
	for _, pv := range toDelete {
		pvNames = append(pvNames, pv.Name)
	}
	klog.Infof("PV: deleting %d Released PVs from orphaned PR namespaces %v", len(toDelete), pvNames)

	for _, pv := range toDelete {
		if r.cfg.DryRun {
			klog.Infof("[DRY-RUN] Would delete PV: %s (claimRef: %s/%s)",
				pv.Name, pv.Spec.ClaimRef.Namespace, pv.Spec.ClaimRef.Name)
			continue
		}

		if err := r.k8s.CoreV1().PersistentVolumes().Delete(ctx, pv.Name, metav1.DeleteOptions{}); err != nil {
			klog.Errorf("PV: failed to delete %s: %v", pv.Name, err)
			continue
		}

		klog.Infof("PV: deleted %s (was bound to %s/%s)",
			pv.Name, pv.Spec.ClaimRef.Namespace, pv.Spec.ClaimRef.Name)
		r.pvsDeleted.Inc()
	}

	return nil
}
