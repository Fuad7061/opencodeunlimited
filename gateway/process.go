package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// RingLogger stores the last N log lines in memory for fast inspection in the Admin Dashboard.
type RingLogger struct {
	mu    sync.Mutex
	lines []string
	max   int
}

func NewRingLogger(max int) *RingLogger {
	return &RingLogger{max: max, lines: make([]string, 0, max)}
}

func (r *RingLogger) Add(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lines) >= r.max {
		copy(r.lines, r.lines[1:])
		r.lines[len(r.lines)-1] = line
	} else {
		r.lines = append(r.lines, line)
	}
}

func (r *RingLogger) Snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.lines))
	copy(out, r.lines)
	return out
}

// ProcessManager supervises opencode2api and optional tor fallback.
type ProcessManager struct {
	mu        sync.Mutex
	stateDir  string
	engineBin string
	engineCmd *exec.Cmd
	torCmd    *exec.Cmd
	logs      *RingLogger
	stopping  bool
	startedAt time.Time
}

func NewProcessManager(stateDir, engineBin string) *ProcessManager {
	return &ProcessManager{
		stateDir:  stateDir,
		engineBin: engineBin,
		logs:      NewRingLogger(200),
		startedAt: time.Now(),
	}
}

func (pm *ProcessManager) pipeOutput(tag string, r io.Reader) {
	sc := bufio.NewScanner(r)
	buf := make([]byte, 0, 64*1024)
	sc.Buffer(buf, 512*1024)
	for sc.Scan() {
		line := fmt.Sprintf("[%s] %s", tag, sc.Text())
		pm.logs.Add(line)
		fmt.Println(line)
	}
}

func (pm *ProcessManager) startTorLocked() {
	torBin, err := exec.LookPath("tor")
	if err != nil {
		pm.logs.Add("[tor] tor binary not found, skipping tor fallback")
		return
	}
	torData := filepath.Join(pm.stateDir, "tor-data")
	_ = os.MkdirAll(torData, 0o700)
	cmd := exec.Command(torBin,
		"--SocksPort", "127.0.0.1:19050",
		"--ControlPort", "127.0.0.1:19051",
		"--CookieAuthentication", "0",
		"--DataDirectory", torData,
		"--Log", "notice stdout",
	)
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		pm.logs.Add(fmt.Sprintf("[tor] failed to start: %v", err))
		return
	}
	pm.torCmd = cmd
	if stdout != nil {
		go pm.pipeOutput("tor", stdout)
	}
	if stderr != nil {
		go pm.pipeOutput("tor", stderr)
	}
	pm.logs.Add(fmt.Sprintf("[tor] started (pid=%d) on 127.0.0.1:19050", cmd.Process.Pid))
}

func (pm *ProcessManager) startEngineLocked(cfg *GatewayConfig) error {
	if _, err := os.Stat(pm.engineBin); err != nil {
		pm.logs.Add(fmt.Sprintf("[engine] binary not found at %s (running in gateway-only mode)", pm.engineBin))
		return nil
	}

	cmd := exec.Command(pm.engineBin)
	cmd.Env = append(os.Environ(),
		"CONFIG_PATH="+filepath.Join(pm.stateDir, "config.json"),
		"STATE_DIR="+pm.stateDir,
		fmt.Sprintf("LISTEN_ADDRESS=127.0.0.1:%d", cfg.EnginePort),
	)
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start engine: %w", err)
	}
	pm.engineCmd = cmd
	pm.startedAt = time.Now()
	if stdout != nil {
		go pm.pipeOutput("engine", stdout)
	}
	if stderr != nil {
		go pm.pipeOutput("engine", stderr)
	}
	pm.logs.Add(fmt.Sprintf("[engine] started (pid=%d) on 127.0.0.1:%d", cmd.Process.Pid, cfg.EnginePort))

	go func(c *exec.Cmd) {
		err := c.Wait()
		pm.mu.Lock()
		defer pm.mu.Unlock()
		if pm.stopping || pm.engineCmd != c {
			return
		}
		pm.logs.Add(fmt.Sprintf("[engine] exited unexpectedly (%v), restarting in 2s...", err))
		time.Sleep(2 * time.Second)
		if !pm.stopping {
			cfgLoaded, _, loadErr := LoadOrInitConfig(pm.stateDir)
			if loadErr == nil {
				_ = pm.startEngineLocked(cfgLoaded)
			}
		}
	}(cmd)

	return nil
}

func stopCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
	}
}

func (pm *ProcessManager) Start(cfg *GatewayConfig) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.stopping = false
	if cfg.EnableTor {
		pm.startTorLocked()
	}
	return pm.startEngineLocked(cfg)
}

func (pm *ProcessManager) Restart(cfg *GatewayConfig) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.stopping = true
	stopCmd(pm.engineCmd)
	pm.engineCmd = nil
	stopCmd(pm.torCmd)
	pm.torCmd = nil
	pm.stopping = false
	if cfg.EnableTor {
		pm.startTorLocked()
	}
	return pm.startEngineLocked(cfg)
}

func (pm *ProcessManager) Stop() {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.stopping = true
	stopCmd(pm.engineCmd)
	pm.engineCmd = nil
	stopCmd(pm.torCmd)
	pm.torCmd = nil
}

func (pm *ProcessManager) UptimeSeconds() int64 {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return int64(time.Since(pm.startedAt).Seconds())
}

// RenewTorCircuit requests a new Tor exit circuit via ControlPort 127.0.0.1:19051.
func (pm *ProcessManager) RenewTorCircuit() {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:19051", 500*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(1 * time.Second))
	_, _ = conn.Write([]byte("AUTHENTICATE\r\nSIGNAL NEWNYM\r\nQUIT\r\n"))
}
