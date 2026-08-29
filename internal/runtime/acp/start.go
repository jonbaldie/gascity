package acp

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sort"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

type acpProcess struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	stderrBuf *limitedWriter
}

func (p *Provider) reserveStart(ctx context.Context, name string, cfg runtime.Config) (context.Context, *sessionConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if existing, ok := p.conns[name]; ok {
		if existing.alive() {
			return nil, nil, fmt.Errorf("%w: session %q", runtime.ErrSessionExists, name)
		}
		delete(p.conns, name)
	}
	if p.socketAlive(name) {
		return nil, nil, fmt.Errorf("%w: session %q", runtime.ErrSessionExists, name)
	}
	hsCtx, hsCancel := context.WithCancel(ctx)
	sentinel := &sessionConn{
		connectionState: connectionState{done: make(chan struct{}), cancel: hsCancel},
		promptState:     promptState{pending: make(map[int64]chan JSONRPCMessage)},
	}
	p.conns[name] = sentinel
	if cfg.WorkDir != "" {
		p.workDirs[name] = cfg.WorkDir
	}
	return hsCtx, sentinel, nil
}

func (p *Provider) clearStartReservation(name string, sentinel *sessionConn, cleanupMeta bool) {
	p.mu.Lock()
	if p.conns[name] == sentinel {
		delete(p.conns, name)
		delete(p.workDirs, name)
		if cleanupMeta {
			p.cleanupMeta(name)
		}
	}
	p.mu.Unlock()
}

func (p *Provider) startACPProcess(name string, cfg runtime.Config) (*acpProcess, error) {
	command := startupCommand(cfg)
	if command == "" {
		return nil, fmt.Errorf("acp provider requires a command")
	}
	cmd := exec.Command("sh", "-c", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if cfg.WorkDir != "" {
		cmd.Dir = cfg.WorkDir
	}
	cmd.Env = startupEnvironment(cfg.Env)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("creating stdin pipe for %q: %w", name, err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("creating stdout pipe for %q: %w", name, err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("creating stderr pipe for %q: %w", name, err)
	}
	stderrBuf := &limitedWriter{max: 4096}
	go drainStderr(stderrR, stderrBuf)
	cmd.Stderr = stderrW
	if err := cmd.Start(); err != nil {
		stderrW.Close() //nolint:errcheck
		return nil, fmt.Errorf("starting session %q: %w", name, err)
	}
	stderrW.Close() //nolint:errcheck
	return &acpProcess{cmd: cmd, stdin: stdinPipe, stdout: stdoutPipe, stderrBuf: stderrBuf}, nil
}

func startupCommand(cfg runtime.Config) string {
	command := cfg.Command
	if cfg.PromptSuffix == "" {
		return command
	}
	if cfg.PromptFlag != "" {
		return command + " " + cfg.PromptFlag + " " + cfg.PromptSuffix
	}
	return command + " " + cfg.PromptSuffix
}

func startupEnvironment(overrides map[string]string) []string {
	env := os.Environ()
	if len(overrides) == 0 {
		return env
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+overrides[key])
	}
	return env
}

func drainStderr(stderr io.ReadCloser, buf *limitedWriter) {
	defer stderr.Close() //nolint:errcheck
	data := make([]byte, 4096)
	for {
		n, err := stderr.Read(data)
		if n > 0 {
			buf.Write(data[:n]) //nolint:errcheck
		}
		if err != nil {
			return
		}
	}
}

func (p *Provider) connectACPProcess(name string, process *acpProcess) (*sessionConn, error) {
	processDone := make(chan struct{})
	lis, err := p.startControlSocket(name, process.cmd, processDone)
	if err != nil {
		killACPProcess(process)
		return nil, fmt.Errorf("creating control socket for %q: %w", name, err)
	}
	sc := newSessionConn(process.cmd, process.stdin, lis, p.cfg.outputBufferLines(), processDone)
	go sc.readLoop(process.stdout)
	go p.monitorACPProcess(name, process.cmd, sc, lis, processDone)
	return sc, nil
}

func (p *Provider) monitorACPProcess(name string, cmd *exec.Cmd, sc *sessionConn, lis net.Listener, processDone chan struct{}) {
	_ = cmd.Wait()
	<-sc.readDone
	sc.drainPending()
	sc.closeActivityPublisher()
	lis.Close()                 //nolint:errcheck
	os.Remove(p.sockPath(name)) //nolint:errcheck
	_ = os.Remove(p.sockNamePath(name))
	close(processDone)
}

func (p *Provider) performACPHandshake(ctx context.Context, sc *sessionConn, workDir string, mcpServers []runtime.MCPServerConfig) error {
	handshakeCtx, cancel := context.WithTimeout(ctx, p.cfg.handshakeTimeout())
	defer cancel()
	return p.handshake(handshakeCtx, sc, workDir, mcpServers)
}

func killACPProcess(process *acpProcess) {
	process.stdin.Close() //nolint:errcheck
	_ = syscall.Kill(-process.cmd.Process.Pid, syscall.SIGKILL)
	_ = process.cmd.Wait()
}

func terminateACPProcess(process *acpProcess, sc *sessionConn) {
	process.stdin.Close() //nolint:errcheck
	_ = syscall.Kill(-process.cmd.Process.Pid, syscall.SIGKILL)
	<-sc.done
}

func (p *Provider) setupActivityPublication(name string, sc *sessionConn) error {
	seed := time.Now()
	if err := p.publishActivity(name, seed); err != nil {
		return fmt.Errorf("publishing initial activity for %q: %w", name, err)
	}
	publisher := newActivityPublisher(
		activityPublishInterval,
		time.Now(),
		func(stamp time.Time) error { return p.publishActivity(name, stamp) },
		func(err error) {
			fmt.Fprintf(os.Stderr, "acp: publishing activity for %q: %v\n", name, err)
		},
	)
	if err := sc.installActivityPublisher(publisher, seed); err != nil {
		return fmt.Errorf("starting activity publication for %q: %w", name, err)
	}
	return nil
}

func (p *Provider) commitACPStart(name string, sentinel, sc *sessionConn, process *acpProcess) error {
	p.mu.Lock()
	if p.conns[name] != sentinel {
		p.mu.Unlock()
		terminateACPProcess(process, sc)
		p.mu.Lock()
		if _, replaced := p.conns[name]; !replaced {
			p.cleanupMeta(name)
		}
		p.mu.Unlock()
		return fmt.Errorf("session %q was stopped during startup", name)
	}
	p.conns[name] = sc
	p.mu.Unlock()
	return nil
}

func (p *Provider) startFailure(name string, process *acpProcess, sc *sessionConn, sentinel *sessionConn, err error) error {
	terminateACPProcess(process, sc)
	p.clearStartReservation(name, sentinel, false)
	if stderr := process.stderrBuf.String(); stderr != "" {
		return fmt.Errorf("acp handshake for %q: %w\nagent stderr:\n%s", name, err, stderr)
	}
	return fmt.Errorf("acp handshake for %q: %w", name, err)
}

func (p *Provider) activityStartFailure(name string, process *acpProcess, sc *sessionConn, sentinel *sessionConn, err error) error {
	terminateACPProcess(process, sc)
	p.clearStartReservation(name, sentinel, true)
	return err
}

func (p *Provider) completeACPStart(name string, cfg runtime.Config, hsCtx context.Context, sentinel *sessionConn, process *acpProcess, sc *sessionConn) error {
	if err := p.performACPHandshake(hsCtx, sc, cfg.WorkDir, cfg.MCPServers); err != nil {
		return p.startFailure(name, process, sc, sentinel, err)
	}
	if err := hsCtx.Err(); err != nil {
		terminateACPProcess(process, sc)
		p.clearStartReservation(name, sentinel, false)
		return fmt.Errorf("session %q was stopped during startup", name)
	}
	if err := p.setupActivityPublication(name, sc); err != nil {
		return p.activityStartFailure(name, process, sc, sentinel, err)
	}
	if err := p.commitACPStart(name, sentinel, sc, process); err != nil {
		return err
	}
	if cfg.Nudge != "" {
		_ = p.Nudge(name, runtime.TextContent(cfg.Nudge))
	}
	return nil
}

// Start spawns an ACP agent process, performs the JSON-RPC handshake, and
// optionally sends the initial nudge. Returns an error if a session with
// that name already exists or the handshake fails.
func (p *Provider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	hsCtx, sentinel, err := p.reserveStart(ctx, name, cfg)
	if err != nil {
		return err
	}
	clearReservation := func() { p.clearStartReservation(name, sentinel, false) }
	if err := runtime.StageWorkDir(cfg.WorkDir, cfg.OverlayDir, cfg.CopyFiles); err != nil {
		clearReservation()
		return fmt.Errorf("staging workdir for %q: %w", name, err)
	}
	process, err := p.startACPProcess(name, cfg)
	if err != nil {
		clearReservation()
		return err
	}
	sc, err := p.connectACPProcess(name, process)
	if err != nil {
		clearReservation()
		return err
	}
	return p.completeACPStart(name, cfg, hsCtx, sentinel, process, sc)
}
