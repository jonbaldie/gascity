package k8s

import (
	"encoding/base64"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/gastownhall/gascity/internal/runtime"
)

const (
	podManagedDoltHost = "dolt.gc.svc.cluster.local"
	podManagedDoltPort = "3307"
)

func controllerCityPath(cfgEnv map[string]string) string {
	ctrlCity := strings.TrimSpace(cfgEnv["GC_CITY"])
	if ctrlCity == "" {
		ctrlCity = strings.TrimSpace(cfgEnv["GC_CITY_PATH"])
	}
	if ctrlCity == "" {
		ctrlCity = strings.TrimSpace(cfgEnv["GC_CITY_ROOT"])
	}
	return ctrlCity
}

func remapControllerPathToPod(val, ctrlCity string) string {
	val = strings.TrimSpace(val)
	ctrlCity = strings.TrimSpace(ctrlCity)
	if val == "" || ctrlCity == "" {
		return val
	}
	if val == ctrlCity || strings.HasPrefix(val, ctrlCity+"/") {
		return "/workspace" + val[len(ctrlCity):]
	}
	return val
}

func projectedPodWorkDir(cfg runtime.Config) string {
	podWorkDir := "/workspace"
	ctrlCity := controllerCityPath(cfg.Env)
	if ctrlCity != "" && cfg.WorkDir != "" && cfg.WorkDir != ctrlCity {
		if rel, ok := strings.CutPrefix(cfg.WorkDir, ctrlCity+"/"); ok {
			podWorkDir = "/workspace/" + rel
		}
	}
	return podWorkDir
}

func projectedPodStoreRoot(cfg runtime.Config, podWorkDir string) string {
	storeRoot := strings.TrimSpace(cfg.Env["GC_STORE_ROOT"])
	if storeRoot == "" {
		storeRoot = strings.TrimSpace(cfg.WorkDir)
	}
	if storeRoot == "" {
		storeRoot = controllerCityPath(cfg.Env)
	}
	storeRoot = remapControllerPathToPod(storeRoot, controllerCityPath(cfg.Env))
	if storeRoot == "" {
		return podWorkDir
	}
	return storeRoot
}

// projectedPodDoltEnv adapts the controller projection to a pod-visible Dolt
// target. Managed-local controller projections intentionally omit GC_DOLT_HOST
// and use a host-local runtime port; pods translate that blank-host managed
// shape to the provider-configured in-cluster alias at this adapter edge so
// agents still consume one GC_DOLT_* connection contract. Explicit
// GC_DOLT_HOST values are preserved as written.
// BEADS_DOLT_SERVER_HOST/PORT are compatibility mirrors derived from the GC
// projection, not independent input authorities.
func controllerLocalDoltHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	switch host {
	case "", "127.0.0.1", "localhost", "0.0.0.0", "::1", "::":
		return true
	default:
		return false
	}
}

func projectedPodDoltEnv(cfgEnv map[string]string, managedHost, managedPort string) (map[string]string, error) {
	host := strings.TrimSpace(cfgEnv["GC_DOLT_HOST"])
	port := strings.TrimSpace(cfgEnv["GC_DOLT_PORT"])
	managedHost = strings.TrimSpace(managedHost)
	managedPort = strings.TrimSpace(managedPort)
	if managedHost == "" {
		managedHost = podManagedDoltHost
	}
	if managedPort == "" {
		managedPort = podManagedDoltPort
	}

	switch {
	case host == "" && port == "":
		return map[string]string{}, nil
	case host != "" && port == "":
		return nil, fmt.Errorf("requires both GC_DOLT_HOST and GC_DOLT_PORT when GC_DOLT_HOST is set")
	case controllerLocalDoltHost(host):
		host = managedHost
		port = managedPort
	}

	projected := map[string]string{
		"GC_DOLT_HOST":           host,
		"GC_DOLT_PORT":           port,
		"BEADS_DOLT_SERVER_HOST": host,
		"BEADS_DOLT_SERVER_PORT": port,
	}
	return projected, nil
}

// buildPod creates a pod manifest compatible with gc-session-k8s.
// Same labels, annotations, container names, volumes, and tmux-inside-pod
// pattern so mixed-mode migration works.
type podIdentifiers struct {
	name       string
	podName    string
	label      string
	agentLabel string
}

func buildPod(name string, cfg runtime.Config, p *Provider) (*corev1.Pod, error) {
	identity := podIdentity(name, cfg)
	podWorkDir := projectedPodWorkDir(cfg)
	ctrlCity := controllerCityPath(cfg.Env)
	tmuxCmd := buildPodCommand(cfg, p.prebaked, podWorkDir, ctrlCity)
	env, err := buildPodEnv(cfg.Env, podWorkDir, p.managedServiceHost, p.managedServicePort)
	if err != nil {
		return nil, err
	}
	mainVolMounts, volumes := podVolumes(cfg, p.prebaked, ctrlCity)
	resources, err := buildResources(p)
	if err != nil {
		return nil, err
	}
	linuxUsername := cfg.Env["LINUX_USERNAME"]
	pod := podManifest(identity, p, podWorkDir, tmuxCmd, env, resources, mainVolMounts, volumes, linuxUsername)
	addPodStaging(pod, cfg, p, ctrlCity)
	return pod, nil
}

func podIdentity(name string, cfg runtime.Config) podIdentifiers {
	agentName := cfg.Env["GC_ALIAS"]
	if agentName == "" {
		agentName = cfg.Env["GC_AGENT"]
	}
	if agentName == "" {
		agentName = "unknown"
	}
	return podIdentifiers{
		name: name, podName: SanitizeName(name), label: SanitizeLabel(name), agentLabel: SanitizeLabel(agentName),
	}
}

func buildPodCommand(cfg runtime.Config, prebaked bool, podWorkDir, ctrlCity string) string {
	agentCmd := cfg.Command
	if agentCmd == "" {
		agentCmd = "/bin/bash"
	}
	if ctrlCity != "" {
		agentCmd = strings.ReplaceAll(agentCmd, ctrlCity, "/workspace")
	}
	cmdB64 := base64.StdEncoding.EncodeToString([]byte(agentCmd))
	preStartCmds := encodedPreStartCommands(cfg.PreStart, ctrlCity)
	linuxUsername := cfg.Env["LINUX_USERNAME"]
	userSetup := dynamicUserSetup(linuxUsername, podWorkDir)
	wsWait := ""
	if !prebaked {
		wsWait = `while [ ! -f /workspace/.gc-workspace-ready ]; do sleep 0.5; done; `
	}
	return tmuxCommand(userSetup, wsWait, preStartCmds, cmdB64, linuxUsername, podWorkDir)
}

func encodedPreStartCommands(commands []string, ctrlCity string) string {
	var encoded string
	for _, command := range commands {
		if ctrlCity != "" {
			command = strings.ReplaceAll(command, ctrlCity, "/workspace")
		}
		commandB64 := base64.StdEncoding.EncodeToString([]byte(command))
		encoded += fmt.Sprintf("echo '%s' | base64 -d | sh; ", commandB64)
	}
	return encoded
}

func dynamicUserSetup(linuxUsername, podWorkDir string) string {
	if linuxUsername == "" {
		return ""
	}
	return fmt.Sprintf(
		`id "%s" >/dev/null 2>&1 || useradd -m -s /bin/bash "%s"; `+
			`echo "%s ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/"%s" && chmod 0440 /etc/sudoers.d/"%s"; `+
			`mkdir -p "%s" && chown -R "%s" "%s"; `+
			`export HOME="/home/%s"; `,
		linuxUsername, linuxUsername,
		linuxUsername, linuxUsername, linuxUsername,
		podWorkDir, linuxUsername, podWorkDir,
		linuxUsername,
	)
}

func tmuxCommand(userSetup, wsWait, preStartCmds, cmdB64, linuxUsername, podWorkDir string) string {
	credCopy := `mkdir -p $HOME/.claude && cp -rL /tmp/claude-secret/. $HOME/.claude/ 2>/dev/null; git config --global --add safe.directory '*' 2>/dev/null; `
	if linuxUsername != "" {
		return fmt.Sprintf(
			"%s%s%s%sCMD=$(echo '%s' | base64 -d) && "+
				`su - %s -c "cd %s && tmux new-session -d -s %s \"$CMD\" && sleep infinity"`,
			userSetup, credCopy, wsWait, preStartCmds, cmdB64,
			linuxUsername, podWorkDir, tmuxSession,
		)
	}
	return fmt.Sprintf(
		"%s%s%sCMD=$(echo '%s' | base64 -d) && tmux new-session -d -s %s \"$CMD\" && sleep infinity",
		credCopy, wsWait, preStartCmds, cmdB64, tmuxSession,
	)
}

func podVolumes(cfg runtime.Config, prebaked bool, ctrlCity string) ([]corev1.VolumeMount, []corev1.Volume) {
	var mainVolMounts []corev1.VolumeMount
	var volumes []corev1.Volume
	if !prebaked {
		mainVolMounts = append(mainVolMounts, corev1.VolumeMount{Name: "ws", MountPath: "/workspace"})
		volumes = append(volumes, corev1.Volume{
			Name: "ws", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
	}
	mainVolMounts = append(mainVolMounts, corev1.VolumeMount{
		Name: "claude-config", MountPath: "/tmp/claude-secret", ReadOnly: true,
	})
	volumes = append(volumes, corev1.Volume{
		Name: "claude-config", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: "claude-credentials", Optional: boolPtr(true)},
		},
	})
	if !prebaked && ctrlCity != "" && ctrlCity != cfg.WorkDir {
		mainVolMounts = append(mainVolMounts, corev1.VolumeMount{Name: "city", MountPath: ctrlCity})
		volumes = append(volumes, corev1.Volume{
			Name: "city", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
	}
	return mainVolMounts, volumes
}

func podManifest(identity podIdentifiers, p *Provider, podWorkDir, tmuxCmd string, env []corev1.EnvVar, resources corev1.ResourceRequirements, mainVolMounts []corev1.VolumeMount, volumes []corev1.Volume, linuxUsername string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: identity.podName, Namespace: p.namespace,
			Labels:      map[string]string{"app": "gc-agent", "gc-session": identity.label, "gc-agent": identity.agentLabel},
			Annotations: map[string]string{"gc-session-name": identity.name},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: p.serviceAccount,
			RestartPolicy:      corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name: "agent", Image: p.image, ImagePullPolicy: corev1.PullAlways,
				WorkingDir: podWorkDir, Command: []string{"/bin/sh", "-c"}, Args: []string{tmuxCmd},
				Env: env, Stdin: true, TTY: true, Resources: resources, VolumeMounts: mainVolMounts,
				SecurityContext: agentSecurityContext(linuxUsername),
			}},
			Volumes: volumes,
		},
	}
}

func addPodStaging(pod *corev1.Pod, cfg runtime.Config, p *Provider, ctrlCity string) {
	if p.prebaked || !needsStaging(cfg, ctrlCity) {
		return
	}
	initVolMounts := []corev1.VolumeMount{{Name: "ws", MountPath: "/workspace"}}
	if ctrlCity != "" && ctrlCity != cfg.WorkDir {
		initVolMounts = append(initVolMounts, corev1.VolumeMount{Name: "city", MountPath: "/city-stage"})
	}
	pod.Spec.InitContainers = []corev1.Container{{
		Name: "stage", Image: p.image, ImagePullPolicy: corev1.PullIfNotPresent,
		Command:      []string{"sh", "-c", "while [ ! -f /workspace/.gc-ready ]; do sleep 0.5; done"},
		VolumeMounts: initVolMounts,
	}}
}

// agentSecurityContext returns a container security context.
// When a dynamic linux username is configured, the container starts as root
// (UID 0) so it can create the user at runtime before dropping privileges.
// When no dynamic user is set, returns nil (uses Dockerfile default: gcagent).
func agentSecurityContext(linuxUsername string) *corev1.SecurityContext {
	if linuxUsername == "" {
		return nil
	}
	var rootUID int64
	return &corev1.SecurityContext{
		RunAsUser: &rootUID,
	}
}

// buildPodEnv creates the env var list for the agent container.
// Removes controller-only vars, strips deprecated K8s compatibility inputs,
// and remaps pod-visible ones.
func buildPodEnv(cfgEnv map[string]string, podWorkDir, managedServiceHost, managedServicePort string) ([]corev1.EnvVar, error) {
	env := podBaseEnv(cfgEnv, podWorkDir)
	projectedDolt, err := projectedPodDoltEnv(cfgEnv, managedServiceHost, managedServicePort)
	if err != nil {
		return nil, err
	}
	env = appendProjectedPodEnv(env, projectedDolt)
	env = append(env, corev1.EnvVar{Name: "GC_TMUX_SESSION", Value: tmuxSession})
	env = append(env, corev1.EnvVar{Name: "CLAUDE_CONFIG_DIR", Value: podClaudeConfigDir(cfgEnv["LINUX_USERNAME"])})
	env = append(env, podGitHubTokenEnv())
	return env, nil
}

func podBaseEnv(cfgEnv map[string]string, podWorkDir string) []corev1.EnvVar {
	// Start with cfg.Env, removing controller-only vars.
	// Auth creds (GC_DOLT_USER, GC_DOLT_PASSWORD, BEADS_DOLT_*_USER/PASSWORD) intentionally pass through.
	skip := map[string]bool{
		"GC_BEADS":               true,
		"GC_SESSION":             true,
		"GC_EVENTS":              true,
		"GC_K8S_DOLT_HOST":       true,
		"GC_K8S_DOLT_PORT":       true,
		"GC_DOLT_HOST":           true,
		"GC_DOLT_PORT":           true,
		"BEADS_DOLT_SERVER_HOST": true,
		"BEADS_DOLT_SERVER_PORT": true,
	}

	ctrlCity := controllerCityPath(cfgEnv)

	var env []corev1.EnvVar
	for k, v := range cfgEnv {
		if skip[k] {
			continue
		}
		env = append(env, corev1.EnvVar{Name: k, Value: podVisibleEnvValue(k, v, podWorkDir, ctrlCity)})
	}
	return env
}

func podVisibleEnvValue(key, value, podWorkDir, ctrlCity string) string {
	switch key {
	case "GC_CITY", "GC_CITY_PATH", "GC_CITY_ROOT":
		return "/workspace"
	case "GC_DIR":
		return podWorkDir
	case "GC_STORE_ROOT", "GC_RIG_ROOT", "BEADS_DIR", "GT_ROOT", "GC_CITY_RUNTIME_DIR", "GC_PACK_STATE_DIR", "GC_PACK_DIR":
		return remapControllerPathToPod(value, ctrlCity)
	default:
		return value
	}
}

func appendProjectedPodEnv(env []corev1.EnvVar, projectedDolt map[string]string) []corev1.EnvVar {
	projectedKeys := make([]string, 0, len(projectedDolt))
	for key := range projectedDolt {
		projectedKeys = append(projectedKeys, key)
	}
	sort.Strings(projectedKeys)
	for _, key := range projectedKeys {
		env = append(env, corev1.EnvVar{Name: key, Value: projectedDolt[key]})
	}
	return env
}

func podClaudeConfigDir(linuxUser string) string {
	if linuxUser != "" {
		return "/home/" + linuxUser + "/.claude"
	}
	return "/home/gcagent/.claude"
}

func podGitHubTokenEnv() corev1.EnvVar {
	// Inject GITHUB_TOKEN from optional K8s secret for git push in pods.
	return corev1.EnvVar{
		Name: "GITHUB_TOKEN",
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "git-credentials"},
				Key:                  "token",
				Optional:             boolPtr(true),
			},
		},
	}
}

// needsStaging returns true if the session config requires file staging
// via init container.
func needsStaging(cfg runtime.Config, ctrlCity string) bool {
	if cfg.OverlayDir != "" {
		return true
	}
	if len(cfg.CopyFiles) > 0 {
		return true
	}
	// Rig agents have a work_dir subdirectory.
	if cfg.WorkDir != "" && cfg.WorkDir != ctrlCity {
		return true
	}
	return false
}

// buildResources creates resource requirements from the provider config.
// Returns an error if any resource quantity string is invalid, instead of
// panicking via MustParse.
func buildResources(p *Provider) (corev1.ResourceRequirements, error) {
	req := corev1.ResourceRequirements{}
	var err error
	req.Requests, err = buildResourceList(
		"GC_K8S_CPU_REQUEST", p.cpuRequest, "GC_K8S_MEM_REQUEST", p.memRequest,
	)
	if err != nil {
		return req, err
	}
	req.Limits, err = buildResourceList(
		"GC_K8S_CPU_LIMIT", p.cpuLimit, "GC_K8S_MEM_LIMIT", p.memLimit,
	)
	if err != nil {
		return req, err
	}
	return req, nil
}

func buildResourceList(cpuName, cpuValue, memoryName, memoryValue string) (corev1.ResourceList, error) {
	if cpuValue == "" && memoryValue == "" {
		return nil, nil
	}
	resources := corev1.ResourceList{}
	if cpuValue != "" {
		quantity, err := parseResourceQuantity(cpuName, cpuValue)
		if err != nil {
			return resources, err
		}
		resources[corev1.ResourceCPU] = quantity
	}
	if memoryValue != "" {
		quantity, err := parseResourceQuantity(memoryName, memoryValue)
		if err != nil {
			return resources, err
		}
		resources[corev1.ResourceMemory] = quantity
	}
	return resources, nil
}

func parseResourceQuantity(name, value string) (resource.Quantity, error) {
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return quantity, fmt.Errorf("parsing %s %q: %w", name, value, err)
	}
	return quantity, nil
}

func boolPtr(b bool) *bool { return &b }
