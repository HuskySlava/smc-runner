package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"smc-runner/internal/secret"
)

const checkTimeout = 20 * time.Minute

// runCheck runs one check command in the worktree and logs its output. It
// stops with ctx (a cancelled task, smc shutting down): the error is ctx's then.
func (e *Engine) runCheck(ctx context.Context, id, dir, command string) (string, error) {
	e.say("%s: check: %s", id, command)
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	// Its own process group, so what the shell started (go test, say) stops too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second // a process that left the group may hold the output open
	// Checks run repo code: keep smc's tokens from it.
	cmd.Env = secret.Strip(cmd.Environ())
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	switch {
	case parent.Err() != nil:
		return out.String(), parent.Err() // not the check's failure: no log, no fix round
	case ctx.Err() != nil:
		err = fmt.Errorf("timed out after %s", checkTimeout)
	}

	logDir := e.taskDir("logs", id)
	if mkErr := os.MkdirAll(logDir, 0o755); mkErr == nil {
		n, _ := filepath.Glob(filepath.Join(logDir, "*"))
		status := "ok"
		if err != nil {
			status = err.Error()
		}
		body := fmt.Sprintf("$ %s\n# %s\n\n%s", command, status, out.String())
		os.WriteFile(filepath.Join(logDir, fmt.Sprintf("%02d-check.log", len(n)+1)), []byte(body), 0o644)
	}
	return out.String(), err
}
