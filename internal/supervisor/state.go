package supervisor

import (
	"fmt"
	"time"
)

// State is the lifecycle state of a tunnel.
type State string

const (
	StateStopped  State = "Stopped"
	StateStarting State = "Starting"
	StateRunning  State = "Running"
	StateBackoff  State = "Backoff"
	StateFailing  State = "Failing"
	// StateAuthRequired means the credentials of the tunnel's kube context are
	// rejected: the tunnel is paused until they work again.
	StateAuthRequired State = "AuthRequired"
)

// NoticeKind says what a Notice is about.
type NoticeKind string

const (
	// NoticeAuthRequired: the tunnels of a kube context were paused because
	// its credentials are rejected.
	NoticeAuthRequired NoticeKind = "auth_required"
	// NoticeAuthRecovered: the credentials work again and tunnels resumed.
	NoticeAuthRecovered NoticeKind = "auth_recovered"
)

// Notice is something the user should be told about right away.
type Notice struct {
	Kind        NoticeKind
	KubeContext string
	Title       string
	Message     string
}

// Status is a snapshot of a tunnel's state for the control API / TUI.
type Status struct {
	Name        string    `json:"name"`
	Hostname    string    `json:"hostname"`
	PathPrefix  string    `json:"path_prefix,omitempty"`
	LocalPort   int       `json:"local_port"`
	KubeContext string    `json:"kube_context,omitempty"`
	Namespace   string    `json:"namespace,omitempty"`
	Target      string    `json:"target,omitempty"`
	RemotePort  int       `json:"remote_port,omitempty"`
	State       State     `json:"state"`
	PID         int       `json:"pid,omitempty"`
	StartedAt   time.Time `json:"started_at,omitempty"`
	Uptime      string    `json:"uptime,omitempty"`
	Restarts    int       `json:"restarts"`
	LastError   string    `json:"last_error,omitempty"`
	HealthOK    bool      `json:"health_ok"`
	LastHealth  time.Time `json:"last_health,omitempty"`
	// Source is the config file the tunnel comes from (main config or a
	// tunnels.d file).
	Source string `json:"source,omitempty"`
}

// InternalTarget is the in-cluster destination the tunnel forwards to, e.g.
// "digital-sta/svc/prometheus-operated:9090". Empty if the target is unknown.
func (s Status) InternalTarget() string {
	if s.Target == "" {
		return ""
	}
	return fmt.Sprintf("%s/%s:%d", s.Namespace, s.Target, s.RemotePort)
}

// Route is the client-facing address the tunnel answers on: hostname plus
// path prefix, e.g. "eshop.dev.example.com/contentful".
func (s Status) Route() string {
	return s.Hostname + s.PathPrefix
}
