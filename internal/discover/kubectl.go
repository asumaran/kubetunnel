// Package discover finds the Kubernetes route object (Istio VirtualService,
// Gateway API HTTPRoute or Ingress) that serves a public hostname and
// translates it into the Services kubetunnel can port-forward to. Whatever it
// cannot translate faithfully (regex or exact matches, weighted backends,
// header matches, redirects, a Service without selector) comes back as a
// Manual item with the object found; it never guesses.
package discover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/asumaran/kubetunnel/internal/config"
)

// Kubectl runs `kubectl <args>` and returns its stdout. A non-zero exit is
// an error that carries stderr (see *CmdError). Tests inject a fake.
type Kubectl interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

// CmdError is a failed kubectl run.
type CmdError struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *CmdError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = e.Err.Error()
	}
	return fmt.Sprintf("kubectl %s: %s", strings.Join(e.Args, " "), msg)
}

func (e *CmdError) Unwrap() error { return e.Err }

// ExecKubectl runs the real kubectl binary with the config's environment
// additions (the same PATH and variables the daemon gives kubectl).
type ExecKubectl struct {
	Env     config.EnvironmentConfig
	Timeout time.Duration
}

func (k ExecKubectl) Run(ctx context.Context, args ...string) ([]byte, error) {
	timeout := k.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Env = environ(k.Env)
	// Same as the supervisor: kill kubectl's whole process group so a
	// credential helper (gcloud) holding the pipes cannot keep Run waiting.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, &CmdError{Args: args, Stderr: stderr.String(), Err: err}
	}
	return stdout.Bytes(), nil
}

func environ(ec config.EnvironmentConfig) []string {
	env := os.Environ()
	if len(ec.PathAdditions) > 0 {
		path := os.Getenv("PATH")
		for _, p := range ec.PathAdditions {
			if !strings.Contains(path, p) {
				path = p + ":" + path
			}
		}
		env = append(env, "PATH="+path)
	}
	for k, v := range ec.Extra {
		env = append(env, k+"="+v)
	}
	return env
}

// isMissingResourceType reports a kubectl error for a resource type the
// cluster does not serve (its CRD is not installed).
func isMissingResourceType(err error) bool {
	var ce *CmdError
	if !errors.As(err, &ce) {
		return false
	}
	return strings.Contains(ce.Stderr, "the server doesn't have a resource type")
}

// isNotFound reports a kubectl NotFound error for a named object.
func isNotFound(err error) bool {
	var ce *CmdError
	if !errors.As(err, &ce) {
		return false
	}
	return strings.Contains(ce.Stderr, "(NotFound)")
}
