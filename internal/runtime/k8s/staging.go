package k8s

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// stageFiles copies overlay, copy_files, and rig workdir into the pod
// via the init container, then signals it to exit.
func stageFiles(ctx context.Context, ops k8sOps, podName string, cfg runtime.Config, ctrlCity string, warn io.Writer) error {
	// Wait for init container to be running (up to 60s).
	if err := waitForInitContainer(ctx, ops, podName, 60*time.Second); err != nil {
		return err
	}

	podWorkDir := stagedWorkDir(cfg.WorkDir, ctrlCity)
	stageRigWorkDir(ctx, ops, podName, cfg.WorkDir, ctrlCity, podWorkDir, warn)
	stagePackOverlays(ctx, ops, podName, cfg.PackOverlayDirs, warn)
	stageAgentOverlay(ctx, ops, podName, cfg.OverlayDir, warn)
	stageCopyFiles(ctx, ops, podName, cfg.CopyFiles, warn)
	mirrorCityRuntime(ctx, ops, podName, cfg.WorkDir, ctrlCity)
	return signalStageReady(ctx, ops, podName)
}

func stagedWorkDir(workDir, ctrlCity string) string {
	podWorkDir := "/workspace"
	if ctrlCity == "" || workDir == "" || workDir == ctrlCity {
		return podWorkDir
	}
	if rel, ok := strings.CutPrefix(workDir, ctrlCity+"/"); ok {
		return "/workspace/" + rel
	}
	return podWorkDir
}

func stageRigWorkDir(ctx context.Context, ops k8sOps, podName, workDir, ctrlCity, podWorkDir string, warn io.Writer) {
	if workDir == "" || workDir == ctrlCity {
		return
	}
	if err := copyDirToPod(ctx, ops, podName, "stage", workDir, podWorkDir); err != nil {
		fmt.Fprintf(warn, "gc: warning: staging workdir %s to %s: %v\n", workDir, podWorkDir, err) //nolint:errcheck
	}
}

func stagePackOverlays(ctx context.Context, ops k8sOps, podName string, overlayDirs []string, warn io.Writer) {
	for _, overlayDir := range overlayDirs {
		if err := copyDirToPod(ctx, ops, podName, "stage", overlayDir, "/workspace"); err != nil {
			fmt.Fprintf(warn, "gc: warning: staging pack overlay %s: %v\n", overlayDir, err) //nolint:errcheck
		}
	}
}

func stageAgentOverlay(ctx context.Context, ops k8sOps, podName, overlayDir string, warn io.Writer) {
	if overlayDir == "" {
		return
	}
	if err := copyDirToPod(ctx, ops, podName, "stage", overlayDir, "/workspace"); err != nil {
		fmt.Fprintf(warn, "gc: warning: staging overlay %s: %v\n", overlayDir, err) //nolint:errcheck
	}
}

func stageCopyFiles(ctx context.Context, ops k8sOps, podName string, entries []runtime.CopyEntry, warn io.Writer) {
	for _, entry := range entries {
		dst := copyEntryDestination(entry)
		if err := copyToPod(ctx, ops, podName, "stage", entry.Src, dst); err != nil {
			fmt.Fprintf(warn, "gc: warning: staging copy_file %s → %s: %v\n", entry.Src, dst, err) //nolint:errcheck
		}
	}
}

func copyEntryDestination(entry runtime.CopyEntry) string {
	if entry.RelDst == "" {
		return "/workspace"
	}
	return "/workspace/" + entry.RelDst
}

func mirrorCityRuntime(ctx context.Context, ops k8sOps, podName, workDir, ctrlCity string) {
	if ctrlCity == "" || ctrlCity == workDir {
		return
	}
	_, _ = ops.ExecInPod(ctx, podName, "stage",
		[]string{"sh", "-c", "cp -a /workspace/.gc /city-stage/.gc 2>/dev/null || true"}, nil)
}

func signalStageReady(ctx context.Context, ops k8sOps, podName string) error {
	_, err := ops.ExecInPod(ctx, podName, "stage",
		[]string{"touch", "/workspace/.gc-ready"}, nil)
	return err
}

// waitForInitContainer waits for the init container to be running.
func waitForInitContainer(ctx context.Context, ops k8sOps, podName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pod, err := ops.GetPod(ctx, podName)
		if err != nil {
			time.Sleep(time.Second)
			continue
		}
		if len(pod.Status.InitContainerStatuses) > 0 {
			state := pod.Status.InitContainerStatuses[0].State
			if state.Running != nil {
				return nil
			}
			if state.Terminated != nil {
				// Already finished (shouldn't happen since it waits for sentinel).
				return nil
			}
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("init container not running in pod %s after %s", podName, timeout)
}

// copyDirToPod copies a local directory into the pod via tar-based exec.
func copyDirToPod(ctx context.Context, ops k8sOps, podName, container, srcDir, dstDir string) error {
	info, err := os.Stat(srcDir)
	if err != nil || !info.IsDir() {
		return nil // skip silently if not a directory
	}

	// Create destination directory in the pod.
	_, _ = ops.ExecInPod(ctx, podName, container,
		[]string{"mkdir", "-p", dstDir}, nil)

	// Build tar archive of the source directory.
	var buf bytes.Buffer
	if err := tarDir(srcDir, &buf); err != nil {
		return fmt.Errorf("creating tar of %s: %w", srcDir, err)
	}

	// Extract in the pod.
	_, err = ops.ExecInPod(ctx, podName, container,
		[]string{"tar", "xf", "-", "-C", dstDir}, &buf)
	return err
}

// copyToPod copies a single file or directory to the pod.
func copyToPod(ctx context.Context, ops k8sOps, podName, container, src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return nil // skip silently if source doesn't exist
	}

	if info.IsDir() {
		return copyDirToPod(ctx, ops, podName, container, src, dst)
	}

	// Single file: create parent dir, write via tar.
	parentDir := filepath.Dir(dst)
	_, _ = ops.ExecInPod(ctx, podName, container,
		[]string{"mkdir", "-p", parentDir}, nil)

	var buf bytes.Buffer
	if err := tarFile(src, info, filepath.Base(dst), &buf); err != nil {
		return fmt.Errorf("creating tar of %s: %w", src, err)
	}
	_, err = ops.ExecInPod(ctx, podName, container,
		[]string{"tar", "xf", "-", "-C", parentDir}, &buf)
	return err
}

// tarDir creates a tar archive of a directory's contents.
func tarDir(dir string, w io.Writer) error {
	tw := tar.NewWriter(w)
	defer func() { _ = tw.Close() }()

	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		return writeTarDirEntry(tw, dir, path, info, err)
	})
}

func writeTarDirEntry(tw *tar.Writer, root, path string, info os.FileInfo, walkErr error) error {
	if walkErr != nil {
		return walkErr
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return err
	}
	path, info, skip := resolvedTarEntry(path, info)
	if skip {
		return nil
	}
	header, err := normalizedTarHeader(info, rel)
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	return writeTarFileContent(tw, path, info, header)
}

func resolvedTarEntry(path string, info os.FileInfo) (string, os.FileInfo, bool) {
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", nil, true
		}
		info, err = os.Stat(resolved)
		if err != nil {
			return "", nil, true
		}
		path = resolved
	}
	if info.Mode()&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice) != 0 {
		return "", nil, true
	}
	return path, info, false
}

func normalizedTarHeader(info os.FileInfo, name string) (*tar.Header, error) {
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return nil, err
	}
	header.Name = name
	header.Uid = 0
	header.Gid = 0
	header.Uname = ""
	header.Gname = ""
	return header, nil
}

func writeTarFileContent(tw *tar.Writer, path string, info os.FileInfo, header *tar.Header) error {
	if info.IsDir() {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.CopyN(tw, f, header.Size)
	return err
}

// tarFile creates a tar archive containing a single file.
func tarFile(path string, info os.FileInfo, name string, w io.Writer) error {
	tw := tar.NewWriter(w)
	defer func() { _ = tw.Close() }()

	header, err := normalizedTarHeader(info, name)
	if err != nil {
		return err
	}

	if err := tw.WriteHeader(header); err != nil {
		return err
	}

	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(tw, f)
	return err
}
