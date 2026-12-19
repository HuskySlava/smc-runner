package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"smc-runner/internal/secret"
)

const checkTimeout = 20 * time.Minute

// runCheck runs one check command in the worktree and logs its output.
func (e *Engine) runCheck(id, dir, command string) (string, error) {
	e.say("%s: check: %s", id, command)
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	// Checks run repo code: keep smc's tokens from it.
	cmd.Env = secret.Strip(cmd.Environ())
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() != nil {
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
