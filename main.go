package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"pr-environment-reaper/controller"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

func main() {
	var kubeconfig string
	var reconcileInterval time.Duration
	var dryRun bool
	var gracePeriod time.Duration
	var namespacePattern string
	var githubToken string
	var githubRepo string
	var gitopsRepoURL string
	var gitopsRepoBranch string
	var gitopsToken string
	var listenAddr string

	flag.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file (optional, for local development)")
	flag.DurationVar(&reconcileInterval, "reconcile-interval", 5*time.Minute, "How often to run the reconciliation loop")
	flag.BoolVar(&dryRun, "dry-run", false, "Dry-run mode: log what would be deleted without deleting")
	flag.DurationVar(&gracePeriod, "grace-period", 30*time.Minute, "Minimum age of a PR environment before it can be reaped")
	flag.StringVar(&namespacePattern, "namespace-pattern", os.Getenv("NAMESPACE_PATTERN"), "Regex matching PR namespaces with one capture group for pr-<number> (e.g. ^myapp-(pr-\\d+)$)")
	flag.StringVar(&githubToken, "github-token", os.Getenv("GITHUB_TOKEN"), "GitHub API token")
	flag.StringVar(&githubRepo, "github-repo", os.Getenv("GITHUB_REPO"), "GitHub repository in owner/repo format (e.g. example-org/my-app)")
	flag.StringVar(&gitopsRepoURL, "gitops-repo-url", os.Getenv("GITOPS_REPO_URL"), "GitOps repository HTTPS URL (e.g. https://github.com/example-org/k8s-deployments.git)")
	flag.StringVar(&gitopsRepoBranch, "gitops-repo-branch", "main", "GitOps repository branch")
	flag.StringVar(&gitopsToken, "gitops-token", os.Getenv("GITOPS_TOKEN"), "GitHub PAT with write access to the GitOps repo")
	flag.StringVar(&listenAddr, "listen-addr", ":8080", "Address for health/metrics HTTP server")
	flag.Parse()

	klog.InitFlags(nil)

	if namespacePattern == "" {
		klog.Fatal("Namespace pattern is required (--namespace-pattern or NAMESPACE_PATTERN env var)")
	}
	if githubToken == "" {
		klog.Fatal("GitHub token is required (--github-token or GITHUB_TOKEN env var)")
	}
	if githubRepo == "" {
		klog.Fatal("GitHub repo is required (--github-repo or GITHUB_REPO env var)")
	}
	if gitopsRepoURL == "" {
		klog.Fatal("GitOps repo URL is required (--gitops-repo-url or GITOPS_REPO_URL env var)")
	}
	if gitopsToken == "" {
		klog.Fatal("GitOps token is required (--gitops-token or GITOPS_TOKEN env var)")
	}

	if dryRun {
		klog.Info("DRY-RUN MODE ENABLED — no deletions will occur")
	}

	config, err := buildConfig(kubeconfig)
	if err != nil {
		klog.Fatalf("Failed to build Kubernetes config: %v", err)
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Fatalf("Failed to create Kubernetes client: %v", err)
	}

	cfg := controller.Config{
		ReconcileInterval: reconcileInterval,
		DryRun:            dryRun,
		GracePeriod:       gracePeriod,
		NamespacePattern:  namespacePattern,
		GitHubToken:       githubToken,
		GitHubRepo:        githubRepo,
		GitOpsRepoURL:     gitopsRepoURL,
		GitOpsRepoBranch:  gitopsRepoBranch,
		GitOpsToken:       gitopsToken,
		ListenAddr:        listenAddr,
	}

	ctrl := controller.NewReaper(clientset, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigCh
		klog.Info("Received shutdown signal, stopping reaper...")
		cancel()
	}()

	klog.Infof("Starting PR Environment Reaper (interval=%s, grace=%s, dry-run=%v)",
		reconcileInterval, gracePeriod, dryRun)

	if err := ctrl.Run(ctx); err != nil {
		klog.Fatalf("Error running reaper: %v", err)
	}

	klog.Info("PR Environment Reaper stopped")
}

func buildConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}

	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get in-cluster config: %w", err)
	}

	config.Timeout = 30 * time.Second
	return config, nil
}
