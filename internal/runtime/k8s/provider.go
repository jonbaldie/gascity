package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/gastownhall/gascity/internal/runtime"
)

// Compile-time interface check.
var _ runtime.Provider = (*Provider)(nil)

// Provider is a native Kubernetes session provider using client-go.
// Eliminates subprocess overhead by making direct API calls over reused
// HTTP/2 connections. Pod manifests are compatible with gc-session-k8s.
type Provider struct {
	lifecycleProvider
	interactionProvider
	metadataProvider
	inspectionProvider

	ops k8sOps
	providerConfig
}

type providerConfig struct {
	namespace          string
	image              string
	k8sContext         string
	managedServiceHost string
	managedServicePort string
	cpuRequest         string
	memRequest         string
	cpuLimit           string
	memLimit           string
	serviceAccount     string        // pod service account name (GC_K8S_SERVICE_ACCOUNT)
	prebaked           bool          // skip staging + init container for prebaked images
	postStartSettle    time.Duration // settle time before post-start liveness check
	stderr             io.Writer     // warning output (default os.Stderr)
}

// lifecycleProvider implements session lifecycle operations for Provider.
type lifecycleProvider struct {
	*Provider
}

// interactionProvider implements session interaction operations for Provider.
type interactionProvider struct {
	*Provider
}

// metadataProvider implements session metadata operations for Provider.
type metadataProvider struct {
	*Provider
}

// inspectionProvider implements session inspection operations for Provider.
type inspectionProvider struct {
	*Provider
}

func bindProviderDelegates(p *Provider) {
	p.lifecycleProvider.Provider = p
	p.interactionProvider.Provider = p
	p.metadataProvider.Provider = p
	p.inspectionProvider.Provider = p
}

// NewProvider creates a K8s session provider.
// Configuration is read from environment variables (matching gc-session-k8s):
//   - GC_K8S_NAMESPACE — namespace (default: "gc")
//   - GC_K8S_IMAGE — container image (required for Start)
//   - GC_K8S_CONTEXT — kubectl context (default: current)
//   - GC_K8S_SERVICE_ACCOUNT — pod service account name (default: namespace default)
//   - GC_K8S_CPU_REQUEST, GC_K8S_MEM_REQUEST — resource requests
//   - GC_K8S_CPU_LIMIT, GC_K8S_MEM_LIMIT — resource limits
//
// The in-cluster Dolt service alias defaults to the provider defaults
// (dolt.gc.svc.cluster.local:3307). Pods receive projected GC_DOLT_* env;
// GC_K8S_DOLT_* remains a deprecated compatibility input for the provider-
// managed in-cluster alias only.
//
// Uses rest.InClusterConfig() when running in a pod, falls back to
// clientcmd.BuildConfigFromFlags() for local development.
func NewProvider() (*Provider, error) {
	namespace := envOrDefault("GC_K8S_NAMESPACE", "gc")
	image := os.Getenv("GC_K8S_IMAGE")
	k8sContext := os.Getenv("GC_K8S_CONTEXT")

	restConfig, err := buildRESTConfig(k8sContext)
	if err != nil {
		return nil, fmt.Errorf("building K8s config: %w", err)
	}

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("creating K8s clientset: %w", err)
	}

	managedServiceHost, managedServicePort, err := managedServiceAlias()
	if err != nil {
		return nil, err
	}

	p := &Provider{
		ops: &realK8sOps{
			clientset:  clientset,
			restConfig: restConfig,
			namespace:  namespace,
		},
		providerConfig: providerConfig{
			namespace:          namespace,
			image:              image,
			k8sContext:         k8sContext,
			managedServiceHost: managedServiceHost,
			managedServicePort: managedServicePort,
			cpuRequest:         envOrDefault("GC_K8S_CPU_REQUEST", "500m"),
			memRequest:         envOrDefault("GC_K8S_MEM_REQUEST", "1Gi"),
			cpuLimit:           envOrDefault("GC_K8S_CPU_LIMIT", "2"),
			memLimit:           envOrDefault("GC_K8S_MEM_LIMIT", "4Gi"),
			serviceAccount:     os.Getenv("GC_K8S_SERVICE_ACCOUNT"),
			prebaked:           os.Getenv("GC_K8S_PREBAKED") == "true",
			postStartSettle:    3 * time.Second,
			stderr:             os.Stderr,
		},
	}
	bindProviderDelegates(p)
	return p, nil
}

// newProviderWithOps creates a provider with a custom k8sOps (for testing).
func newProviderWithOps(ops k8sOps) *Provider {
	p := &Provider{
		ops: ops,
		providerConfig: providerConfig{
			namespace:          "test-ns",
			image:              "test-image:latest",
			managedServiceHost: podManagedDoltHost,
			managedServicePort: podManagedDoltPort,
			cpuRequest:         "500m",
			memRequest:         "1Gi",
			cpuLimit:           "2",
			memLimit:           "4Gi",
			stderr:             io.Discard,
		},
	}
	bindProviderDelegates(p)
	return p
}

// Start creates a new K8s pod running a tmux session with the agent command.
func (p *lifecycleProvider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	return startK8sSession(p.Provider, ctx, name, cfg)
}

func startK8sSession(p *Provider, ctx context.Context, name string, cfg runtime.Config) error {
	if p.image == "" {
		return fmt.Errorf("starting session %q: GC_K8S_IMAGE is required", name)
	}
	podName := SanitizeName(name)
	label := SanitizeLabel(name)

	if err := prepareExistingK8sPod(ctx, p, name, label); err != nil {
		return err
	}

	_, err := createK8sPod(ctx, p, name, cfg)
	if err != nil {
		return err
	}

	cleanup := k8sStartupCleanup(p, podName)
	if err := runK8sStartup(ctx, p, name, podName, cfg, cleanup); err != nil {
		return err
	}

	// Send initial nudge if configured (matches tmux adapter step 6).
	if cfg.Nudge != "" {
		_ = p.Nudge(name, runtime.TextContent(cfg.Nudge))
	}

	return nil
}

func createK8sPod(ctx context.Context, p *Provider, name string, cfg runtime.Config) (*corev1.Pod, error) {
	pod, err := buildPod(name, cfg, p)
	if err != nil {
		return nil, fmt.Errorf("building pod for session %q: %w", name, err)
	}
	if _, err := p.ops.CreatePod(ctx, pod); err != nil {
		return nil, fmt.Errorf("creating pod for session %q: %w", name, err)
	}
	return pod, nil
}

func k8sStartupCleanup(p *Provider, podName string) func(string) {
	return func(_ string) {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = p.ops.DeletePod(cleanupCtx, podName, 5)
	}
}

func runK8sStartup(ctx context.Context, p *Provider, name, podName string, cfg runtime.Config, cleanup func(string)) error {
	ctrlCity := cfg.Env["GC_CITY"]
	if err := stageK8sWorkspace(ctx, p, podName, cfg, ctrlCity); err != nil {
		cleanup("staging failed")
		return fmt.Errorf("staging files for session %q: %w", name, err)
	}
	if err := waitForK8sWorkspace(ctx, p, podName, cleanup); err != nil {
		return err
	}
	initializeK8sWorkspace(ctx, p, podName, ctrlCity)
	warnK8sBeadsInit(ctx, p, podName, cfg)
	if err := waitForK8sTmux(ctx, p, podName, cleanup); err != nil {
		return err
	}
	configureK8sSession(ctx, p, podName, cfg)
	return verifyK8sSession(ctx, p, name, podName, cleanup)
}

func stageK8sWorkspace(ctx context.Context, p *Provider, podName string, cfg runtime.Config, ctrlCity string) error {
	if p.prebaked || !needsStaging(cfg, ctrlCity) {
		return nil
	}
	return stageFiles(ctx, p.ops, podName, cfg, ctrlCity, p.stderr)
}

func waitForK8sWorkspace(ctx context.Context, p *Provider, podName string, cleanup func(string)) error {
	if err := waitForPodRunning(ctx, p.ops, podName, 120*time.Second); err != nil {
		cleanup("pod not running")
		return fmt.Errorf("waiting for pod %q: %w", podName, err)
	}
	return nil
}

func initializeK8sWorkspace(ctx context.Context, p *Provider, podName, ctrlCity string) {
	if p.prebaked {
		return
	}
	if ctrlCity != "" {
		if err := initCityInPod(ctx, p.ops, podName, ctrlCity); err != nil {
			fmt.Fprintf(p.stderr, "gc: warning: initCityInPod for %s: %v\n", podName, err) //nolint:errcheck
		}
	}
	if _, err := p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"touch", "/workspace/.gc-workspace-ready"}, nil); err != nil {
		fmt.Fprintf(p.stderr, "gc: warning: touch .gc-workspace-ready in %s: %v\n", podName, err) //nolint:errcheck
	}
}

func warnK8sBeadsInit(ctx context.Context, p *Provider, podName string, cfg runtime.Config) {
	podWorkDir := projectedPodWorkDir(cfg)
	if err := initBeadsInPod(ctx, p.ops, podName, cfg, podWorkDir, p.managedServiceHost, p.managedServicePort); err != nil {
		fmt.Fprintf(p.stderr, "gc: warning: initBeadsInPod for %s: %v\n", podName, err) //nolint:errcheck
	}
}

func waitForK8sTmux(ctx context.Context, p *Provider, podName string, cleanup func(string)) error {
	if err := waitForTmux(ctx, p.ops, podName, 60*time.Second); err != nil {
		cleanup("tmux not ready")
		return fmt.Errorf("waiting for tmux in pod %q: %w", podName, err)
	}
	return nil
}

func configureK8sSession(ctx context.Context, p *Provider, podName string, cfg runtime.Config) {
	_, _ = p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "pipe-pane", "-t", tmuxSession, "-o", "cat >> /tmp/agent-output.log"}, nil)
	for _, command := range cfg.SessionSetup {
		if command == "" {
			continue
		}
		_, _ = p.ops.ExecInPod(ctx, podName, "agent",
			[]string{"sh", "-c", command}, nil)
	}
	configureK8sSessionScript(ctx, p, podName, cfg.SessionSetupScript)
}

func configureK8sSessionScript(ctx context.Context, p *Provider, podName, path string) {
	if path == "" {
		return
	}
	script, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(p.stderr, "gc: warning: reading session_setup_script %q for %s: %v\n", path, podName, err) //nolint:errcheck
		return
	}
	_, _ = p.ops.ExecInPod(ctx, podName, "agent", []string{"sh"}, strings.NewReader(string(script)))
}

func verifyK8sSession(ctx context.Context, p *Provider, name, podName string, cleanup func(string)) error {
	if err := waitForK8sPostStartSettle(ctx, p, name, cleanup); err != nil {
		return err
	}
	_, tmuxErr := p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "has-session", "-t", tmuxSession}, nil)
	if tmuxErr != nil {
		cleanup("session died immediately after startup")
		return fmt.Errorf("%w: session %q died immediately after startup: %w",
			runtime.ErrSessionDiedDuringStartup, name, tmuxErr)
	}
	return nil
}

func waitForK8sPostStartSettle(ctx context.Context, p *Provider, name string, cleanup func(string)) error {
	if p.postStartSettle <= 0 {
		return nil
	}
	timer := time.NewTimer(p.postStartSettle)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		cleanup("post-start settle canceled")
		return fmt.Errorf("waiting for post-start settle for session %q: %w", name, ctx.Err())
	case <-timer.C:
		return nil
	}
}

func prepareExistingK8sPod(ctx context.Context, p *Provider, name, label string) error {
	existing, err := p.ops.ListPods(ctx, "gc-session="+label, "")
	if err != nil || len(existing) == 0 {
		return nil
	}
	pod := &existing[0]
	if err := existingK8sPodStartError(ctx, p, pod, name); err != nil {
		return err
	}
	_ = p.ops.DeletePod(ctx, pod.Name, 5)
	_ = waitForDeletion(ctx, p.ops, pod.Name, 30*time.Second)
	return nil
}

func existingK8sPodStartError(ctx context.Context, p *Provider, pod *corev1.Pod, name string) error {
	if pod.Status.Phase != corev1.PodRunning {
		return nil
	}
	_, tmuxErr := p.ops.ExecInPod(ctx, pod.Name, "agent",
		[]string{"tmux", "has-session", "-t", tmuxSession}, nil)
	if tmuxErr == nil {
		return fmt.Errorf("%w: session %q (pod: %s)", runtime.ErrSessionExists, name, pod.Name)
	}
	if time.Since(pod.CreationTimestamp.Time) < startupGracePeriod {
		return fmt.Errorf("%w: session %q (pod: %s)", runtime.ErrSessionInitializing, name, pod.Name)
	}
	return nil
}

// Stop deletes the pod for the named session. Idempotent.
func (p *lifecycleProvider) Stop(name string) error {
	ctx := context.Background()
	label := SanitizeLabel(name)

	pods, err := p.ops.ListPods(ctx, "gc-session="+label, "")
	if err != nil {
		return nil // best-effort
	}
	for i := range pods {
		_ = p.ops.DeletePod(ctx, pods[i].Name, 5)
	}
	return nil
}

// Interrupt sends Ctrl-C to the tmux session inside the pod.
func (p *lifecycleProvider) Interrupt(name string) error {
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return nil // best-effort
	}
	_, _ = p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "send-keys", "-t", tmuxSession, "C-c"}, nil)
	return nil
}

// IsRunning reports whether the session has a running pod with a live tmux session.
func (p *lifecycleProvider) IsRunning(name string) bool {
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return false
	}
	// Pod Running + tmux session alive.
	_, err = p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "has-session", "-t", tmuxSession}, nil)
	return err == nil
}

// IsAttached reports whether a user terminal is connected to the tmux
// session inside the pod.
func (p *lifecycleProvider) IsAttached(name string) bool {
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return false
	}
	output, err := p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "display-message", "-t", tmuxSession, "-p", "#{session_attached}"}, nil)
	if err != nil {
		return false
	}
	return strings.TrimSpace(output) == "1"
}

// Attach shells out to kubectl exec -it for full TTY passthrough.
func (p *lifecycleProvider) Attach(name string) error {
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return fmt.Errorf("attach: no running pod for session %q", name)
	}

	args := []string{}
	if p.k8sContext != "" {
		args = append(args, "--context", p.k8sContext)
	}
	args = append(args, "-n", p.namespace, "exec", "-it", podName, "--",
		"tmux", "attach", "-t", tmuxSession)

	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// ProcessAlive checks if the named processes are running inside the pod.
func (p *lifecycleProvider) ProcessAlive(name string, processNames []string) bool {
	if len(processNames) == 0 {
		return true
	}
	ctx := context.Background()
	label := SanitizeLabel(name)

	pods, err := p.ops.ListPods(ctx, "gc-session="+label, "")
	if err != nil || len(pods) == 0 {
		return false
	}
	pod := &pods[0]

	// Check deletionTimestamp — pod in graceful shutdown is not alive.
	if pod.DeletionTimestamp != nil {
		return false
	}
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}

	for _, pname := range processNames {
		_, err := p.ops.ExecInPod(ctx, pod.Name, "agent",
			[]string{"pgrep", "-f", pname}, nil)
		if err == nil {
			return true
		}
	}
	return false
}

// Nudge types a message into the tmux session followed by Enter.
// Uses -l (literal mode) so tmux key names in the message text are not
// interpreted as keystrokes. Content blocks are flattened to text.
func (p *interactionProvider) Nudge(name string, content []runtime.ContentBlock) error {
	message := runtime.FlattenText(content)
	if message == "" {
		return nil
	}
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return nil // best-effort
	}
	_, _ = p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "send-keys", "-t", tmuxSession, "-l", message}, nil)
	_, _ = p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "send-keys", "-t", tmuxSession, "Enter"}, nil)
	return nil
}

// SendKeys sends bare keystrokes to the tmux session.
func (p *interactionProvider) SendKeys(name string, keys ...string) error {
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return nil // best-effort
	}
	args := []string{"tmux", "send-keys", "-t", tmuxSession}
	args = append(args, keys...)
	_, _ = p.ops.ExecInPod(ctx, podName, "agent", args, nil)
	return nil
}

// RunLive re-applies session_live commands. Not yet supported for K8s.
func (p *interactionProvider) RunLive(_ string, _ runtime.Config) error {
	return nil
}

// SetMeta stores a key-value pair in the tmux environment.
func (p *metadataProvider) SetMeta(name, key, value string) error {
	ctx := context.Background()
	podName, err := findPod(ctx, p.Provider, name)
	if err != nil {
		return nil // best-effort
	}
	_, _ = p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "set-environment", "-t", tmuxSession, key, value}, nil)
	return nil
}

// GetMeta retrieves a metadata value from the tmux environment.
func (p *metadataProvider) GetMeta(name, key string) (string, error) {
	ctx := context.Background()
	podName, err := findPod(ctx, p.Provider, name)
	if err != nil {
		return "", nil
	}
	output, err := p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "show-environment", "-t", tmuxSession, key}, nil)
	if err != nil {
		return "", nil
	}
	output = strings.TrimSpace(output)
	// tmux output: "KEY=VALUE" (set), "-KEY" (unset).
	if strings.HasPrefix(output, "-") {
		return "", nil // explicitly unset
	}
	if _, val, ok := strings.Cut(output, "="); ok {
		return val, nil
	}
	return "", nil
}

// RemoveMeta removes a metadata key from the tmux environment.
func (p *metadataProvider) RemoveMeta(name, key string) error {
	ctx := context.Background()
	podName, err := findPod(ctx, p.Provider, name)
	if err != nil {
		return nil // best-effort
	}
	_, _ = p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "set-environment", "-t", tmuxSession, "-u", key}, nil)
	return nil
}

// Peek captures the last N lines of tmux pane output.
func (p *inspectionProvider) Peek(name string, lines int) (string, error) {
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return "", nil
	}
	var cmd []string
	if lines > 0 {
		cmd = []string{"tmux", "capture-pane", "-t", tmuxSession, "-p", "-S", "-" + strconv.Itoa(lines)}
	} else {
		cmd = []string{"tmux", "capture-pane", "-t", tmuxSession, "-p", "-S", "-"}
	}
	output, err := p.ops.ExecInPod(ctx, podName, "agent", cmd, nil)
	if err != nil {
		return "", nil
	}
	return output, nil
}

// ListRunning returns names of all running sessions with the given prefix.
func (p *inspectionProvider) ListRunning(prefix string) ([]string, error) {
	ctx := context.Background()
	pods, err := p.ops.ListPods(ctx, "app=gc-agent", "status.phase=Running")
	if err != nil {
		return nil, err
	}
	var names []string
	for i := range pods {
		pod := &pods[i]
		// Prefer annotation (raw name) over label (sanitized).
		name := pod.Annotations["gc-session-name"]
		if name == "" {
			name = pod.Labels["gc-session"]
		}
		if name == "" {
			continue
		}
		if prefix == "" || strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	return names, nil
}

// GetLastActivity returns the time of the last I/O in the tmux session.
func (p *inspectionProvider) GetLastActivity(name string) (time.Time, error) {
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return time.Time{}, nil
	}
	output, err := p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "display-message", "-t", tmuxSession, "-p", "#{session_activity}"}, nil)
	if err != nil {
		return time.Time{}, nil
	}
	epoch := strings.TrimSpace(output)
	if epoch == "" {
		return time.Time{}, nil
	}
	secs, err := strconv.ParseInt(epoch, 10, 64)
	if err != nil {
		return time.Time{}, nil
	}
	return time.Unix(secs, 0), nil
}

// ClearScrollback clears the tmux scrollback buffer.
func (p *inspectionProvider) ClearScrollback(name string) error {
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return nil // best-effort
	}
	_, _ = p.ops.ExecInPod(ctx, podName, "agent",
		[]string{"tmux", "clear-history", "-t", tmuxSession}, nil)
	return nil
}

// Capabilities reports K8s provider capabilities. The K8s provider
// supports activity tracking via tmux session_activity but does not
// support attachment detection from the controller host.
func (p *inspectionProvider) Capabilities() runtime.ProviderCapabilities {
	return runtime.ProviderCapabilities{
		CanReportActivity: true,
	}
}

// SleepCapability reports that k8s sessions can participate in timed-only
// idle sleep. The controller cannot observe attachment state from the host.
func (p *inspectionProvider) SleepCapability(string) runtime.SessionSleepCapability {
	return runtime.SessionSleepCapabilityTimedOnly
}

// CopyTo copies a local file/directory into the pod via tar.
func (p *inspectionProvider) CopyTo(name, src, relDst string) error {
	ctx := context.Background()
	podName, err := findRunningPod(ctx, p.Provider, name)
	if err != nil {
		return nil // best-effort
	}
	dst := "/workspace"
	if relDst != "" {
		dst = "/workspace/" + relDst
	}
	return copyToPod(ctx, p.ops, podName, "agent", src, dst)
}

// --- Internal helpers ---

// findRunningPod finds a running pod by session label.
func findRunningPod(ctx context.Context, p *Provider, name string) (string, error) {
	label := SanitizeLabel(name)
	pods, err := p.ops.ListPods(ctx, "gc-session="+label, "status.phase=Running")
	if err != nil {
		return "", err
	}
	if len(pods) == 0 {
		return "", fmt.Errorf("no running pod for session %q", name)
	}
	return pods[0].Name, nil
}

// findPod finds a pod by session label (any phase).
func findPod(ctx context.Context, p *Provider, name string) (string, error) {
	label := SanitizeLabel(name)
	pods, err := p.ops.ListPods(ctx, "gc-session="+label, "")
	if err != nil {
		return "", err
	}
	if len(pods) == 0 {
		return "", fmt.Errorf("no pod for session %q", name)
	}
	return pods[0].Name, nil
}

// waitForDeletion waits for a pod to be deleted.
func waitForDeletion(ctx context.Context, ops k8sOps, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		_, err := ops.GetPod(ctx, name)
		if err != nil {
			return nil // gone
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("pod %s not deleted after %s", name, timeout)
}

// waitForPodRunning waits for the pod to reach Running phase.
func waitForPodRunning(ctx context.Context, ops k8sOps, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		running, err := podRunningProbe(ctx, ops, name)
		if err != nil {
			return err
		}
		if running {
			return nil
		}
		if err := waitForK8sPoll(ctx); err != nil {
			return err
		}
	}
	return fmt.Errorf("pod %s not running after %s", name, timeout)
}

func podRunningProbe(ctx context.Context, ops k8sOps, name string) (bool, error) {
	pod, err := ops.GetPod(ctx, name)
	if err != nil {
		return false, nil
	}
	switch pod.Status.Phase {
	case corev1.PodRunning:
		return true, nil
	case corev1.PodFailed:
		return false, fmt.Errorf("pod %s failed", name)
	default:
		return false, nil
	}
}

func waitForK8sPoll(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
		return nil
	}
}

// waitForTmux waits for the tmux session to be available inside the pod.
func waitForTmux(ctx context.Context, ops k8sOps, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		_, err := ops.ExecInPod(ctx, name, "agent",
			[]string{"tmux", "has-session", "-t", tmuxSession}, nil)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("tmux session not ready in pod %s after %s", name, timeout)
}

// initCityInPod copies the city directory and runs gc init inside the pod.
func initCityInPod(ctx context.Context, ops k8sOps, podName, ctrlCity string) error {
	// Copy city dir (excluding .gc/) into the pod.
	if err := copyDirToPod(ctx, ops, podName, "agent", ctrlCity, "/tmp/city-src"); err != nil {
		return err
	}
	// Run gc init --from with GC_DOLT=skip so gc init does not attempt to
	// start a local Dolt server. Pod sessions consume the projected GC_DOLT_*
	// connection target through env; they do not rewrite canonical .beads files.
	_, err := ops.ExecInPod(ctx, podName, "agent",
		[]string{"env", "GC_DOLT=skip", "gc", "init", "--from", "/tmp/city-src", "/workspace"}, nil)
	if err != nil {
		return err
	}
	// Clean up.
	_, _ = ops.ExecInPod(ctx, podName, "agent",
		[]string{"rm", "-rf", "/tmp/city-src"}, nil)
	return nil
}

// initBeadsInPod ensures the pod workspace has usable .beads state. It keeps
// the older warning-only self-heal behavior for prebaked or older staged
// workspaces by patching existing metadata and bootstrapping missing state.
func initBeadsInPod(ctx context.Context, ops k8sOps, podName string, cfg runtime.Config, workDir, managedServiceHost, managedServicePort string) error {
	projected, err := projectedPodDoltEnv(cfg.Env, managedServiceHost, managedServicePort)
	if err != nil {
		return err
	}
	if len(projected) == 0 {
		return nil
	}
	doltHost := projected["GC_DOLT_HOST"]
	doltPort := projected["GC_DOLT_PORT"]
	storeRoot := projectedPodStoreRoot(cfg, workDir)
	prefix := strings.TrimSpace(cfg.Env["GC_BEADS_PREFIX"])
	if prefix == "" {
		return fmt.Errorf("missing projected GC_BEADS_PREFIX")
	}

	portNum, err := strconv.Atoi(doltPort)
	if err != nil {
		return fmt.Errorf("invalid projected GC_DOLT_PORT %q: %w", doltPort, err)
	}
	patchJSON, err := json.Marshal(map[string]any{
		"dolt_server_host": doltHost,
		"dolt_server_port": portNum,
	})
	if err != nil {
		return fmt.Errorf("marshaling beads patch: %w", err)
	}
	patchB64 := base64.StdEncoding.EncodeToString(patchJSON)
	prefixB64 := base64.StdEncoding.EncodeToString([]byte(prefix))
	storeRootB64 := base64.StdEncoding.EncodeToString([]byte(storeRoot))

	patchCmd := fmt.Sprintf(
		`WD=$(echo '%s' | base64 -d) && cd "$WD" && PATCH=$(echo '%s' | base64 -d) && `+
			`if [ -f .beads/metadata.json ]; then `+
			`python3 -c "import json,sys; `+
			`m=json.load(open('.beads/metadata.json')); `+
			`p=json.loads(sys.argv[1]); m.update(p); m.pop('project_id', None); `+
			`json.dump(m,open('.beads/metadata.json','w'),indent=2)" "$PATCH" 2>/dev/null || `+
			`python3 -c "import json,sys; `+
			`m=json.load(open('.beads/metadata.json')); `+
			`p=json.loads(sys.stdin.read()); m.update(p); m.pop('project_id', None); `+
			`json.dump(m,open('.beads/metadata.json','w'),indent=2)" <<< "$PATCH"; `+
			`else PREFIX=$(echo '%s' | base64 -d) && `+
			`DOLT_HOST=$(echo '%s' | base64 -d) && `+
			`DOLT_PORT=$(echo '%s' | base64 -d) && `+
			`yes | BEADS_DIR="$WD/.beads" bd init --server --server-host "$DOLT_HOST" --server-port "$DOLT_PORT" -p "$PREFIX" --skip-hooks --skip-agents; fi`,
		storeRootB64, patchB64, prefixB64,
		base64.StdEncoding.EncodeToString([]byte(doltHost)),
		base64.StdEncoding.EncodeToString([]byte(doltPort)),
	)
	_, err = ops.ExecInPod(ctx, podName, "agent", []string{"sh", "-c", patchCmd}, nil)
	return err
}

// verifyBeadsInPod confirms that canonical tracked .beads files are already
// present in the mounted workspace for bd-backed sessions. It intentionally
// does not create or rewrite .beads state inside the pod.
//
//nolint:unparam // tests exercise this helper through the canonical managed service constants.
func verifyBeadsInPod(ctx context.Context, ops k8sOps, podName string, cfg runtime.Config, storeRoot, managedServiceHost, managedServicePort string) error {
	projected, err := projectedPodDoltEnv(cfg.Env, managedServiceHost, managedServicePort)
	if err != nil {
		return err
	}
	if len(projected) == 0 {
		return nil
	}
	_, err = ops.ExecInPod(ctx, podName, "agent", []string{
		"sh", "-c",
		`cd "$1" && test -f .beads/metadata.json && test -f .beads/config.yaml`,
		"sh", storeRoot,
	}, nil)
	if err != nil {
		return fmt.Errorf("canonical .beads files missing or unreadable at %s: %w", storeRoot, err)
	}
	return nil
}

func buildRESTConfig(k8sContext string) (*rest.Config, error) {
	// Try in-cluster first.
	cfg, err := rest.InClusterConfig()
	if err == nil {
		return cfg, nil
	}
	// Fall back to kubeconfig.
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{}
	if k8sContext != "" {
		overrides.CurrentContext = k8sContext
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
}

func managedServiceAlias() (string, string, error) {
	host := strings.TrimSpace(os.Getenv("GC_K8S_DOLT_HOST"))
	port := strings.TrimSpace(os.Getenv("GC_K8S_DOLT_PORT"))
	switch {
	case host == "" && port == "":
		return podManagedDoltHost, podManagedDoltPort, nil
	case host == "" || port == "":
		return "", "", fmt.Errorf("requires both GC_K8S_DOLT_HOST and GC_K8S_DOLT_PORT when either is set")
	default:
		return host, port, nil
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
